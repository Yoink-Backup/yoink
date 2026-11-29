package coordinator

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// materializeEnv is restoreEnv with a procedure whose first restore step materializes the object set "blobs" into
// destination, and whose target service also offers a bucket binding "replayBucket" with the given keys.
func materializeEnv(t *testing.T, destination string, bucketKeys ...string) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	proc := c.Procedure
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "blobs"}, "spec", "artifacts", "blobs")
	steps, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "restore")
	steps = append([]any{map[string]any{"materialize": map[string]any{"artifact": "blobs", "destination": destination, "preserveObjectKeys": true}}}, steps...)
	_ = unstructured.SetNestedSlice(proc.Object, steps, "spec", "actions", "restore")
	_ = unstructured.SetNestedField(c.Profile.Object, map[string]any{"from": "postgres.bucket"}, "spec", "bindings", "replayBucket")
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	binding := map[string]any{}
	for _, k := range bucketKeys {
		binding[k] = "$(service.host)"
	}
	svc, err := e.platform.Resource(RecoveryServices).Get(t.Context(), "source-compatible-postgres", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(svc.Object, map[string]any{"binding": binding}, "spec", "outputs", "bucket")
	if _, err := e.platform.Resource(RecoveryServices).Update(t.Context(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return e, restore, catalogs{raw: raw, point: cat.point}
}

// untilMaterialize runs the drill through its fetch and target, so the next pass releases the materialize step.
func untilMaterialize(t *testing.T, e *env, restore *unstructured.Unstructured, cat catalogs) func() restoreStatus {
	t.Helper()
	ns := restore.GetNamespace()
	reconcile := func() restoreStatus {
		t.Helper()
		b, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		b, _ = e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		var s restoreStatus
		_ = api.Decode(b.Object, &s, "status")
		return s
	}
	uid := string(restore.GetUID())
	reconcile()
	finishJob(t, e, ns, shortName(uid, "fetch"), "fetch", map[string]any{"result": map[string]any{"point": point, "files": 1}}, false)
	reconcile()
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return reconcile
}

// finishJob ends a Job with a Pod whose container left report as its termination message.
func finishJob(t *testing.T, e *env, ns, name, container string, report map[string]any, failed bool) {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(report)
	if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	condition := batch.JobComplete
	if failed {
		condition = batch.JobFailed
	}
	j.Status.Conditions = []batch.JobCondition{{Type: condition, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestADrillMaterializesAnObjectSetIntoARunVolumeDirectoryBeforeItsNextStep(t *testing.T) {
	e, restore, cat := materializeEnv(t, "work/repositories")
	reconcile := untilMaterialize(t, e, restore, cat)
	reconcile()
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("materialize Job: %v", err)
	}
	pod := job.Spec.Template.Spec
	args := strings.Join(pod.Containers[0].Args, " ")
	if pod.ServiceAccountName != FetchAccount || !strings.Contains(args, "worker materialize") || !strings.Contains(args, "--artifact blobs") ||
		!strings.Contains(args, "--materialize-dir /work/repositories") || !strings.Contains(args, "--recovery-point "+point) {
		t.Fatalf("materialize Job: %s as %s", args, pod.ServiceAccountName)
	}
	mounts := pod.Containers[0].VolumeMounts
	if !slices.ContainsFunc(mounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" && m.SubPath == "work" && !m.ReadOnly }) ||
		!slices.ContainsFunc(mounts, func(m core.VolumeMount) bool {
			return m.MountPath == "/run/yoink/fetch" && m.SubPath == "fetch" && m.ReadOnly
		}) {
		t.Fatalf("mounts %+v", mounts)
	}
	if _, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), shortName(uid, "r2"), metav1.GetOptions{}); err == nil {
		t.Fatal("the next restore step was released before the object set was materialized")
	}
	finishJob(t, e, ns, shortName(uid, "r1"), "materialize", map[string]any{"result": map[string]any{"objects": 3, "bytes": 3505}}, false)
	s := reconcile()
	i := slices.IndexFunc(s.Steps, func(st api.Step) bool { return st.Name == "restore-1" })
	if i < 0 || s.Steps[i].State != api.Succeeded || s.Steps[i].Message != "3 objects, 3505 bytes" {
		t.Fatalf("steps %+v", s.Steps)
	}
	if _, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), shortName(uid, "r2"), metav1.GetOptions{}); err != nil {
		t.Fatalf("the next restore step follows the materialized set: %v", err)
	}
	if !slices.Contains(stepJobs(uid, s.Steps), shortName(uid, "r1")) {
		t.Fatal("a stop removes the materialize Job")
	}
}

func TestADrillMaterializesAnObjectSetIntoATargetBucketWithItsBindingsSecret(t *testing.T) {
	e, restore, cat := materializeEnv(t, "target.replayBucket", targetBucketKeys...)
	reconcile := untilMaterialize(t, e, restore, cat)
	reconcile()
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("materialize Job: %v", err)
	}
	pod := job.Spec.Template.Spec
	secret := shortName(uid, "target-postgres") + "-bucket"
	if !strings.Contains(strings.Join(pod.Containers[0].Args, " "), "--target /run/yoink/target") ||
		!slices.ContainsFunc(pod.Volumes, func(v core.Volume) bool { return v.Secret != nil && v.Secret.SecretName == secret }) ||
		slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" }) {
		t.Fatalf("a bucket destination mounts its binding's Secret %s: %+v", secret, pod.Volumes)
	}
}

func TestAMaterializeStepWithoutABucketBindingOrFailingJobFailsTheDrill(t *testing.T) {
	e, restore, cat := materializeEnv(t, "target.replayBucket", "endpoint", "bucket")
	s := untilMaterialize(t, e, restore, cat)()
	if s.Phase != api.Failed || stepReasonOf(s, "restore-1") != string(failure.InvalidDeclaration) {
		t.Fatalf("a binding without a bucket's keys: %+v", s)
	}

	e, restore, cat = materializeEnv(t, "work/repositories")
	reconcile := untilMaterialize(t, e, restore, cat)
	reconcile()
	finishJob(t, e, restore.GetNamespace(), shortName(string(restore.GetUID()), "r1"), "materialize",
		map[string]any{"error": "object 0 of set blobs: it does not match its size and SHA-256", "class": string(failure.VerifyMismatch)}, true)
	if s := reconcile(); s.Phase != api.Failed || stepReasonOf(s, "restore-1") != string(failure.VerifyMismatch) {
		t.Fatalf("a mismatched object fails the drill as a mismatch: %+v", s)
	}
}
