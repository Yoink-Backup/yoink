package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// withPrepare gives the env's point a prepare step that reads the store's credential through its prepare binding and
// writes the secret key for the target.
func withPrepare(t *testing.T, cat catalogs) catalogs {
	t.Helper()
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(c.Procedure.Object, map[string]any{
		"credential": map[string]any{"from": "subjectRef", "grantRef": "database-backup-reader", "configRef": "libpq-environment"},
	}, "spec", "prepareBindings")
	_ = unstructured.SetNestedSlice(c.Procedure.Object, []any{map[string]any{
		"bind": "credential", "exec": []any{"derive-key"}, "outputs": map[string]any{"key": map[string]any{"type": "secret", "file": "/work/key"}},
	}}, "spec", "actions", "prepare")
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return catalogs{raw: raw, point: cat.point}
}

type prepared struct {
	t    *testing.T
	e    *env
	r    *unstructured.Unstructured
	cat  catalogs
	uid  string
	step string
}

func (p prepared) reconcile() {
	p.t.Helper()
	b, err := p.e.platform.Resource(Restores).Namespace("shop").Get(p.t.Context(), p.r.GetName(), metav1.GetOptions{})
	if err != nil {
		p.t.Fatal(err)
	}
	r := p.e.runner()
	r.Catalogs = p.cat
	if err := r.ReconcileRestore(p.t.Context(), b); err != nil {
		p.t.Fatal(err)
	}
}

func (p prepared) status() restoreStatus {
	b, _ := p.e.platform.Resource(Restores).Namespace("shop").Get(p.t.Context(), p.r.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	return s
}

func (p prepared) complete(job, container string, result any) {
	p.t.Helper()
	j, err := p.e.kube.BatchV1().Jobs("shop").Get(p.t.Context(), job, metav1.GetOptions{})
	if err != nil {
		p.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": result})
	if _, err := p.e.kube.CoreV1().Pods("shop").Create(p.t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		p.t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := p.e.kube.BatchV1().Jobs("shop").UpdateStatus(p.t.Context(), j, metav1.UpdateOptions{}); err != nil {
		p.t.Fatal(err)
	}
}

// recipient is the run's recipient the step's frozen document names.
func (p prepared) recipient() string {
	p.t.Helper()
	cm, err := p.e.kube.CoreV1().ConfigMaps("shop").Get(p.t.Context(), p.step, metav1.GetOptions{})
	if err != nil {
		p.t.Fatal(err)
	}
	var doc struct {
		SecretRecipient string `json:"secretRecipient"`
	}
	if err := json.Unmarshal([]byte(stepPlan(cm)), &doc); err != nil || doc.SecretRecipient == "" {
		p.t.Fatalf("the prepare step names no recipient: %v", err)
	}
	return doc.SecretRecipient
}

func preparing(t *testing.T) prepared {
	e, restore, cat := restoreEnv(t)
	uid := string(restore.GetUID())
	p := prepared{t: t, e: e, r: restore, cat: withPrepare(t, cat), uid: uid, step: shortName(uid, "p1")}
	p.reconcile()
	p.complete(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	p.reconcile()
	return p
}

// A Restore's prepare step runs after the fetch and before the target: as yoink-prepare, without the run volume, with a
// copy of the store's granted credential, and encrypting its secret output to the run's own recipient. The coordinator
// opens it with the run's identity and keeps it in a Secret of the Restore, labelled as the target's, and only then
// starts the target; the target's removal takes the Secret, the run's identity and the credential's copy with it.
func TestAPrepareStepHandsItsSecretToTheTargetOnly(t *testing.T) {
	p := preparing(t)
	ns := "shop"
	job, err := p.e.kube.BatchV1().Jobs(ns).Get(t.Context(), p.step, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("no prepare Job after the fetch: %v", err)
	}
	spec := job.Spec.Template.Spec
	if spec.ServiceAccountName != PrepareAccount {
		t.Fatalf("the prepare step runs as %s", spec.ServiceAccountName)
	}
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			t.Fatalf("the prepare step mounts the claim %s", v.PersistentVolumeClaim.ClaimName)
		}
	}
	if *job.Spec.Suspend {
		t.Fatal("the dispatcher did not release the prepare step")
	}
	if _, err := p.e.kube.CoreV1().Secrets(ns).Get(t.Context(), p.step+"-grant", metav1.GetOptions{}); err != nil {
		t.Fatalf("no granted copy of the store's credential: %v", err)
	}
	pods, _ := p.e.kube.CoreV1().Pods(ns).List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")})
	if len(pods.Items) != 0 {
		t.Fatal("the target started before its key material was prepared")
	}
	sealed, err := procedure.SealSecret([]byte("the key"), p.recipient())
	if err != nil {
		t.Fatal(err)
	}
	p.complete(p.step, "step", map[string]any{"stepDigest": planDigestOf(t, p.e, ns, p.step), "secrets": map[string]string{"key": sealed}})
	p.reconcile()
	kept, err := p.e.kube.CoreV1().Secrets(ns).Get(t.Context(), shortName(p.uid, "p1-secrets"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the prepared key was not kept: %v", err)
	}
	if string(kept.Data["key"]) != "the key" || !*kept.Immutable || kept.Labels[api.Key("run")] != p.uid || kept.Labels[api.Key("target")] == "" ||
		len(kept.OwnerReferences) != 1 || kept.OwnerReferences[0].UID != p.r.GetUID() {
		t.Fatalf("kept %+v", kept)
	}
	if _, err := p.e.kube.CoreV1().Secrets(ns).Get(t.Context(), p.step+"-grant", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the credential's copy outlived its step: %v", err)
	}
	if stepState(p.status(), "prepare-1") != api.Succeeded {
		t.Fatalf("steps: %+v", p.status().Steps)
	}
	if _, err := p.e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(p.uid, "target-postgres"), metav1.GetOptions{}); err != nil {
		t.Fatalf("the target did not start after the prepare step: %v", err)
	}
	// the restore's end removes the key with the target, and the run's identity from the journal
	b, _ := p.e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), p.r.GetName(), metav1.GetOptions{})
	r := p.e.runner()
	r.Catalogs = p.cat
	if err := r.finishRestore(t.Context(), b, p.status(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.e.kube.CoreV1().Secrets(ns).Get(t.Context(), shortName(p.uid, "p1-secrets"), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the prepared key outlived the target: %v", err)
	}
	if _, err := p.e.kube.CoreV1().Secrets("yoink-journal").Get(t.Context(), prepareIdentityName(p.uid), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the run's identity outlived the target: %v", err)
	}
}

// A secret that does not open with the run's identity, or a step that reports other secrets than it declares, fails
// the step and the Restore before any target starts.
func TestAPreparedSecretThatDoesNotOpenFailsTheRestore(t *testing.T) {
	for name, secrets := range map[string]func(p prepared) map[string]string{
		"another recipient": func(p prepared) map[string]string {
			sealed, _ := procedure.SealSecret([]byte("k"), "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p")
			return map[string]string{"key": sealed}
		},
		"an undeclared secret": func(p prepared) map[string]string {
			sealed, _ := procedure.SealSecret([]byte("k"), p.recipient())
			return map[string]string{"key": sealed, "other": sealed}
		},
		"no secret": func(prepared) map[string]string { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			p := preparing(t)
			p.complete(p.step, "step", map[string]any{"stepDigest": planDigestOf(t, p.e, "shop", p.step), "secrets": secrets(p)})
			p.reconcile()
			s := p.status()
			if s.Phase != api.Failed || stepReasonOf(s, "prepare-1") != "VerifyMismatch" {
				t.Fatalf("phase %s: %+v", s.Phase, s.Steps)
			}
			if pods, _ := p.e.kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")}); len(pods.Items) != 0 {
				t.Fatal("a target started")
			}
			if strings.Contains(s.Steps[len(s.Steps)-1].Message, "k\"") {
				t.Fatal("a secret reached the status")
			}
		})
	}
}

// A namespaced recovery service mounts the prepared secrets it names, read-only, from the Secret of the prepare step that
// wrote each; a secret no prepare step writes fails the target as a declaration.
func TestATargetServiceMountsThePreparedSecretsItNames(t *testing.T) {
	for name, keys := range map[string][]any{"declared": {"key"}, "undeclared": {"other"}} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			service := storeService()
			service["files"] = []any{map[string]any{"path": "/keys", "prepared": map[string]any{"keys": keys}}}
			uid := string(restore.GetUID())
			p := prepared{t: t, e: e, r: restore, cat: withPrepare(t, namespacedProcedure(t, withTarget(t, cat, service))), uid: uid, step: shortName(uid, "p1")}
			p.reconcile()
			p.complete(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
			p.reconcile()
			sealed, _ := procedure.SealSecret([]byte("the key"), p.recipient())
			p.complete(p.step, "step", map[string]any{"stepDigest": planDigestOf(t, e, "shop", p.step), "secrets": map[string]string{"key": sealed}})
			p.reconcile()
			pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(uid, "target-store"), metav1.GetOptions{})
			if name == "undeclared" {
				if s := p.status(); err == nil || s.Phase != api.Failed || stepReasonOf(s, "target") != "InvalidDeclaration" {
					t.Fatalf("phase %s, target %q", s.Phase, stepReasonOf(s, "target"))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var mount core.VolumeMount
			for _, m := range pod.Spec.Containers[0].VolumeMounts {
				if m.MountPath == "/keys" {
					mount = m
				}
			}
			var projected *core.ProjectedVolumeSource
			for _, v := range pod.Spec.Volumes {
				if v.Name == mount.Name {
					projected = v.Projected
				}
			}
			if !mount.ReadOnly || projected == nil || len(projected.Sources) != 1 || projected.Sources[0].Secret.Name != shortName(uid, "p1-secrets") ||
				projected.Sources[0].Secret.Items[0].Key != "key" {
				t.Fatalf("mount %+v volume %+v", mount, projected)
			}
		})
	}
}

// namespacedProcedure makes the point's procedure a BackupProcedure of the DataSet's namespace, whose steps a namespaced
// target profile binds.
func namespacedProcedure(t *testing.T, cat catalogs) catalogs {
	t.Helper()
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Procedure.SetKind("BackupProcedure")
	c.Procedure.SetNamespace("shop")
	_ = unstructured.SetNestedField(c.DataSet.Object, "BackupProcedure", "spec", "procedureRef", "kind")
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return catalogs{raw: raw, point: cat.point}
}
