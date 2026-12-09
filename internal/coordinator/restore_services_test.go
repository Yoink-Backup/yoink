package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// serviceDrill reconciles the env's Restore from cat, and completes a Job with a report.
type serviceDrill struct {
	priorityClass string
	t             *testing.T
	e             *env
	restore       *unstructured.Unstructured
	cat           catalogs
}

func (d serviceDrill) reconcile() error {
	d.t.Helper()
	b, err := d.e.platform.Resource(Restores).Namespace("shop").Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	r := d.e.runner()
	r.Catalogs = d.cat
	r.WorkloadPriorityClassName = d.priorityClass
	return r.ReconcileRestore(d.t.Context(), b)
}

func (d serviceDrill) status() restoreStatus {
	b, _ := d.e.platform.Resource(Restores).Namespace("shop").Get(d.t.Context(), d.restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	return s
}

func (d serviceDrill) complete(job, container string, result any) {
	d.t.Helper()
	ns := "shop"
	j, err := d.e.kube.BatchV1().Jobs(ns).Get(d.t.Context(), job, metav1.GetOptions{})
	if err != nil {
		d.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": result})
	if _, err := d.e.kube.CoreV1().Pods(ns).Create(d.t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		d.t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := d.e.kube.BatchV1().Jobs(ns).UpdateStatus(d.t.Context(), j, metav1.UpdateOptions{}); err != nil {
		d.t.Fatal(err)
	}
}

// fetched runs the restore test to its fetched point.
func (d serviceDrill) fetched() {
	d.t.Helper()
	if err := d.reconcile(); err != nil {
		d.t.Fatal(err)
	}
	fetch := shortName(string(d.restore.GetUID()), "fetch")
	if _, err := d.e.kube.BatchV1().Jobs("shop").Get(d.t.Context(), fetch, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		// a Restore that failed before its fetch ended removed it
		return
	}
	d.complete(fetch, "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	if err := d.reconcile(); err != nil {
		d.t.Fatal(err)
	}
}

// withTarget gives the env's point a namespaced target profile whose one service is the RecoveryService server of the
// namespace, running the namespace's BackupRuntime server, as the catalog freezes them.
func withTarget(t *testing.T, cat catalogs, service map[string]any) catalogs {
	t.Helper()
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Profile = object(g, "RecoveryTargetProfile", "shop", "target", map[string]any{
		"isolation": "private", "storage": map[string]any{"encryption": "required", "lifetime": "request"},
		"services": map[string]any{"store": map[string]any{"imageRef": "server", "kind": "RecoveryService"}},
		"bindings": map[string]any{
			"database":     map[string]any{"from": "store.database"},
			"targetWriter": map[string]any{"from": "store.writerConnection", "configRef": "libpq-environment"},
		},
	})
	c.RecoveryServices = []*unstructured.Unstructured{object(g, "RecoveryService", "shop", "server", service)}
	c.Runtimes = append(c.Runtimes, object(g, "BackupRuntime", "shop", "server", map[string]any{"image": map[string]any{
		"digest": "sha256:" + strings.Repeat("8", 64), "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/server"}},
	}}))
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return catalogs{raw: raw, point: cat.point}
}

func storeService() map[string]any {
	return map[string]any{
		"runtimeRef": map[string]any{"kind": "BackupRuntime", "name": "server"}, "port": int64(8200), "dataPath": "/data",
		"writablePaths": []any{"/tmp"},
		"args":          []any{"server", "-config=/config/server.conf"},
		"files": []any{
			map[string]any{"path": "/config", "configMap": map[string]any{"name": "restore-config", "keys": []any{"server.conf"}}},
			map[string]any{"path": "/seal", "secret": map[string]any{"name": "seal-key", "keys": []any{"key"}}},
		},
		"readiness": map[string]any{"exec": []any{"server", "status"}, "timeout": "5m"},
		"outputs": map[string]any{
			"database":         map[string]any{"value": "store"},
			"writerConnection": map[string]any{"binding": map[string]any{"host": "$(service.host)", "password": "none"}},
		},
	}
}

func TestRestoreWorkloadPriorityClass(t *testing.T) {
	for _, class := range []string{"", "backup-work"} {
		t.Run("class="+class, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			d := serviceDrill{t: t, e: e, restore: restore, cat: withTarget(t, cat, storeService()), priorityClass: class}
			d.fetched()
			uid := string(restore.GetUID())
			fetch, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(uid, "target-store"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			for _, spec := range []core.PodSpec{fetch.Spec.Template.Spec, pod.Spec} {
				if spec.PriorityClassName != class || spec.Priority != nil {
					t.Fatalf("got class %q and priority %v, want class %q with priority assigned by Kubernetes", spec.PriorityClassName, spec.Priority, class)
				}
			}
		})
	}
}

// A namespaced target profile starts a RecoveryService of the DataSet's namespace as the point froze it: the image of
// its namespace's BackupRuntime, its arguments, and each of its file directories mounted read-only from exactly the keys
// of the ConfigMap or Secret it names, which the coordinator never reads.
func TestADrillStartsANamespacedRecoveryServiceWithItsArgumentsAndFiles(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	d := serviceDrill{t: t, e: e, restore: restore, cat: withTarget(t, cat, storeService())}
	d.fetched()
	pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(string(restore.GetUID()), "target-store"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := pod.Spec.Containers[0]
	if c.Image != "registry.example/server@sha256:"+strings.Repeat("8", 64) {
		t.Fatalf("image %s, want the frozen BackupRuntime's", c.Image)
	}
	if strings.Join(c.Args, " ") != "server -config=/config/server.conf" || len(c.Command) != 0 {
		t.Fatalf("command %v args %v, want the image's entrypoint with the declared arguments", c.Command, c.Args)
	}
	if pod.Spec.ServiceAccountName != TargetAccount || *pod.Spec.AutomountServiceAccountToken {
		t.Fatal("the service runs as yoink-target without a token")
	}
	mounts := map[string]core.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.MountPath] = m
	}
	volumes := map[string]core.Volume{}
	for _, v := range pod.Spec.Volumes {
		volumes[v.Name] = v
	}
	config, seal := mounts["/config"], mounts["/seal"]
	if !config.ReadOnly || !seal.ReadOnly {
		t.Fatal("file directories are mounted read-only")
	}
	cm, secret := volumes[config.Name].ConfigMap, volumes[seal.Name].Secret
	if cm == nil || cm.Name != "restore-config" || len(cm.Items) != 1 || cm.Items[0].Key != "server.conf" || cm.Items[0].Path != "server.conf" {
		t.Fatalf("config volume %+v", volumes[config.Name])
	}
	if secret == nil || secret.SecretName != "seal-key" || len(secret.Items) != 1 || secret.Items[0].Key != "key" || *secret.Optional || *secret.DefaultMode != 0o440 {
		t.Fatalf("seal volume %+v", volumes[seal.Name])
	}
	// the coordinator never reads the namespace's Secrets: it only names one for the kubelet
	for _, a := range e.kube.Actions() {
		if a.GetResource().Resource == "secrets" && a.GetVerb() == "get" && strings.Contains(a.(interface{ GetName() string }).GetName(), "seal-key") {
			t.Fatal("the coordinator read the Secret a service mounts")
		}
	}
}

// Only a RecoveryService of the namespace has arguments and files, its files are directories of their own, and its
// arguments are literal: anything else fails the restore test as a declaration of the point.
func TestADrillRefusesFilesArgumentsAndRuntimesAServiceMayNotHave(t *testing.T) {
	for name, change := range map[string]func(service map[string]any, profile *unstructured.Unstructured){
		"a cluster service with files": func(service map[string]any, profile *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(profile.Object, "ClusterRecoveryService", "spec", "services", "store", "kind")
			service["runtimeRef"] = map[string]any{"kind": "ClusterBackupRuntime", "name": "postgres-server"}
		},
		"files at the data path": func(service map[string]any, _ *unstructured.Unstructured) {
			service["files"] = []any{map[string]any{"path": "/data", "secret": map[string]any{"name": "seal-key", "keys": []any{"key"}}}}
		},
		"files from two sources": func(service map[string]any, _ *unstructured.Unstructured) {
			service["files"] = []any{map[string]any{"path": "/seal", "secret": map[string]any{"name": "a", "keys": []any{"k"}}, "configMap": map[string]any{"name": "b", "keys": []any{"k"}}}}
		},
		"a parent key": func(service map[string]any, _ *unstructured.Unstructured) {
			service["files"] = []any{map[string]any{"path": "/seal", "secret": map[string]any{"name": "seal-key", "keys": []any{".."}}}}
		},
		"an expanded argument": func(service map[string]any, _ *unstructured.Unstructured) {
			service["args"] = []any{"$(HOME)"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			service := storeService()
			cat = withTarget(t, cat, service)
			var c enrollment.CaptureCatalog
			if err := json.Unmarshal(cat.raw, &c); err != nil {
				t.Fatal(err)
			}
			change(service, c.Profile)
			if kind, _, _ := unstructured.NestedString(c.Profile.Object, "spec", "services", "store", "kind"); kind == "ClusterRecoveryService" {
				c.RecoveryServices = []*unstructured.Unstructured{object(g, "ClusterRecoveryService", "", "server", service)}
			} else {
				c.RecoveryServices = []*unstructured.Unstructured{object(g, "RecoveryService", "shop", "server", service)}
			}
			cat.raw, _ = json.Marshal(c)
			d := serviceDrill{t: t, e: e, restore: restore, cat: cat}
			d.fetched()
			s := d.status()
			if s.Phase != api.Failed || stepReasonOf(s, "target") != "InvalidDeclaration" {
				t.Fatalf("phase %s, target %q: %+v", s.Phase, stepReasonOf(s, "target"), s.Steps)
			}
		})
	}
}

// A target profile without services starts no target: after the fetch, the restore step runs at once on the run volume.
func TestADrillWithoutTargetServicesRunsItsStepsOnTheRunVolume(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	c.Profile = object(g, "ClusterRecoveryTargetProfile", "", "target", map[string]any{
		"isolation": "private", "storage": map[string]any{"encryption": "required", "lifetime": "request"}, "services": map[string]any{}, "bindings": map[string]any{},
	})
	_ = unstructured.SetNestedSlice(c.Procedure.Object, []any{map[string]any{"stdin": map[string]any{"artifact": "dump"}, "exec": []any{"restore-mirrors"}}}, "spec", "actions", "restore")
	_ = unstructured.SetNestedSlice(c.Procedure.Object, []any{map[string]any{"exec": []any{"check"}}}, "spec", "actions", "verify")
	cat.raw, _ = json.Marshal(c)
	d := serviceDrill{t: t, e: e, restore: restore, cat: cat}
	d.fetched()
	uid := string(restore.GetUID())
	if _, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{}); err != nil {
		t.Fatalf("the restore step was not released after the fetch: %v", err)
	}
	pods, _ := e.kube.CoreV1().Pods("shop").List(t.Context(), metav1.ListOptions{LabelSelector: api.Key("target")})
	if len(pods.Items) != 0 || stepState(d.status(), "target") != "" {
		t.Fatal("a target without services started a service or recorded a target step")
	}
	d.complete(shortName(uid, "r1"), "step", map[string]any{"stepDigest": planDigestOf(t, e, "shop", shortName(uid, "r1"))})
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	d.complete(shortName(uid, "v1"), "step", map[string]any{"stepDigest": planDigestOf(t, e, "shop", shortName(uid, "v1"))})
	if err := d.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := d.status(); s.Phase != api.Succeeded {
		t.Fatalf("phase %s: %+v", s.Phase, s.Steps)
	}
}
