package coordinator

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// materializeEnv is restoreEnv with a procedure whose first restore step materializes the object set "blobs" into
// destination, and whose target service also offers a bucket binding "replayBucket" with the given keys.
func materializeEnv(t *testing.T, destination string, bucketKeys ...string) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	return materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": destination, "preserveObjectKeys": true}, bucketKeys...)
}

// materializeEnvWith is materializeEnv with the materialize step's settings as given.
func materializeEnvWith(t *testing.T, step map[string]any, bucketKeys ...string) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	proc := c.Procedure
	_ = unstructured.SetNestedField(proc.Object, map[string]any{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "blobs"}, "spec", "artifacts", "blobs")
	steps, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "restore")
	steps = append([]any{map[string]any{"materialize": step}}, steps...)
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
		!strings.Contains(args, "--materialize-dir /work/repositories") || !strings.Contains(args, "--recovery-point "+point) ||
		!strings.Contains(args, "--inventory /point/objects.json") || strings.Contains(args, "--sample") {
		t.Fatalf("materialize Job: %s as %s", args, pod.ServiceAccountName)
	}
	mounts := pod.Containers[0].VolumeMounts
	if !slices.ContainsFunc(mounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" && m.SubPath == "work" && !m.ReadOnly }) ||
		!slices.ContainsFunc(mounts, func(m core.VolumeMount) bool {
			return m.MountPath == "/run/yoink/fetch" && m.SubPath == "fetch" && m.ReadOnly
		}) ||
		!slices.ContainsFunc(mounts, func(m core.VolumeMount) bool { return m.MountPath == "/point" && m.SubPath == "point" && m.ReadOnly }) {
		t.Fatalf("mounts %+v", mounts)
	}
	if _, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), shortName(uid, "r2"), metav1.GetOptions{}); err == nil {
		t.Fatal("the next restore step was released before the object set was materialized")
	}
	finishJob(t, e, ns, shortName(uid, "r1"), "materialize", map[string]any{"result": map[string]any{
		"verified": 3, "verifiedBytes": 3505, "written": 3, "writtenBytes": 3505, "milliseconds": 500}}, false)
	s := reconcile()
	i := slices.IndexFunc(s.Steps, func(st api.Step) bool { return st.Name == "restore-1" })
	if i < 0 || s.Steps[i].State != api.Succeeded || s.Steps[i].Message != "checked 3 objects (3.5 kB, 7.0 kB/s); wrote all of them into work/repositories" {
		t.Fatalf("steps %+v", s.Steps)
	}
	want := RestoreObjectSet{Step: "restore-1", Artifact: "blobs", Destination: "work/repositories", VerifiedObjects: 3, VerifiedBytes: 3505,
		WrittenObjects: 3, WrittenBytes: 3505, Milliseconds: 500, BytesPerSecond: 7010}
	if len(s.ObjectSets) != 1 || s.ObjectSets[0] != want {
		t.Fatalf("object sets %+v", s.ObjectSets)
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

// A restore test into a target bucket writes the step's sample, after it checked every object of the set, and records
// what it checked and wrote; the inventory of the sample goes to a file of /work for the verify steps.
func TestADrillWritesASampleOfAnObjectSetIntoItsTargetBucketAndRecordsWhatItChecked(t *testing.T) {
	e, restore, cat := materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "target.replayBucket", "preserveObjectKeys": true,
		"writtenInventory": "/work/blobs-written.json", "sample": map[string]any{"maxObjects": int64(10), "maxBytes": "1Mi"}}, targetBucketKeys...)
	reconcile := untilMaterialize(t, e, restore, cat)
	reconcile()
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("materialize Job: %v", err)
	}
	pod := job.Spec.Template.Spec
	args := strings.Join(pod.Containers[0].Args, " ")
	for _, want := range []string{"--sample --sample-objects 10 --sample-bytes 1048576", "--written-inventory /work/blobs-written.json", "--inventory /point/objects.json"} {
		if !strings.Contains(args, want) {
			t.Errorf("materialize Job without %q: %s", want, args)
		}
	}
	if !slices.ContainsFunc(pod.Containers[0].VolumeMounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" && m.SubPath == "work" && !m.ReadOnly }) {
		t.Fatalf("the written inventory's directory: %+v", pod.Containers[0].VolumeMounts)
	}
	finishJob(t, e, ns, shortName(uid, "r1"), "materialize", map[string]any{"result": map[string]any{
		"verified": 4940, "verifiedBytes": 214_000_000_000, "written": 37, "writtenBytes": 412_000_000, "sampled": true, "milliseconds": 900_000}}, false)
	s := reconcile()
	i := slices.IndexFunc(s.Steps, func(st api.Step) bool { return st.Name == "restore-1" })
	if i < 0 || s.Steps[i].State != api.Succeeded ||
		s.Steps[i].Message != "checked 4940 objects (214 GB, 238 MB/s); wrote a sample of 37 (412 MB) into target.replayBucket and read it back" {
		t.Fatalf("steps %+v", s.Steps)
	}
	if len(s.ObjectSets) != 1 || !s.ObjectSets[0].Sampled || s.ObjectSets[0].WrittenObjects != 37 || s.ObjectSets[0].BytesPerSecond != 237_777_777 {
		t.Fatalf("object sets %+v", s.ObjectSets)
	}
}

// A drill's sample needs no default in the procedure; a real restore writes the whole set.
func TestADrillSamplesATargetBucketByDefault(t *testing.T) {
	e, restore, cat := materializeEnv(t, "target.replayBucket", targetBucketKeys...)
	untilMaterialize(t, e, restore, cat)()
	job, err := e.kube.BatchV1().Jobs(restore.GetNamespace()).Get(t.Context(), shortName(string(restore.GetUID()), "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, "--sample --sample-objects 64 --sample-bytes 536870912") {
		t.Fatalf("a drill's default sample: %s", args)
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

// A step may name how many objects its Job moves or checks at once; the Job's memory and CPU follow the workers, each
// holding a part and its sealed copy and decrypting them.
func TestAMaterializeStepsWorkersSizeItsJob(t *testing.T) {
	e, restore, cat := materializeEnvWith(t, map[string]any{"artifact": "blobs", "destination": "target.replayBucket", "preserveObjectKeys": true,
		"workers": int64(32)}, targetBucketKeys...)
	untilMaterialize(t, e, restore, cat)()
	job, err := e.kube.BatchV1().Jobs(restore.GetNamespace()).Get(t.Context(), shortName(string(restore.GetUID()), "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if args := strings.Join(c.Args, " "); !strings.Contains(args, "--object-workers 32") {
		t.Fatalf("args %s", args)
	}
	sameBounds(t, "32 workers", c.Resources, MaterializeResourcesFor(32))
	small, large := MaterializeResourcesFor(MaterializeObjectWorkers), MaterializeResourcesFor(32)
	if large.Limits.Memory().Cmp(*small.Limits.Memory()) <= 0 || large.Limits.Cpu().Cmp(*small.Limits.Cpu()) <= 0 {
		t.Fatalf("more workers get more memory and CPU: %+v %+v", small, large)
	}
	perWorker := resource.NewQuantity(32*2*repository.PartSize, resource.BinarySI)
	if large.Limits.Memory().Cmp(*perWorker) <= 0 {
		t.Fatalf("32 workers need more than %s", perWorker)
	}
}

// Measured 2026-11-30 on a set of 4943 objects (136 GB) with read grants in batches: 16 workers read 150 MB/s with 1.3
// CPUs and 1.0 GiB at most, 32 workers 149 MB/s with 1.4 CPUs and 1.7 GiB, so the link's limit came at 16. A step
// without workers gets 16, and the Job's requests hold what they used, its limits room above it.
func TestAMaterializeDefaultsToTheWorkersThatReachTheLinksLimit(t *testing.T) {
	if MaterializeObjectWorkers != 16 {
		t.Fatalf("default workers %d", MaterializeObjectWorkers)
	}
	for workers, used := range map[int][2]string{16: {"1300m", "1Gi"}, 32: {"1400m", "1700Mi"}} {
		r := MaterializeResourcesFor(workers)
		cpu, memory := resource.MustParse(used[0]), resource.MustParse(used[1])
		if r.Requests.Cpu().Cmp(cpu) < 0 && workers == 16 {
			t.Errorf("%d workers request %s CPU, used %s", workers, r.Requests.Cpu(), &cpu)
		}
		if r.Requests.Memory().Cmp(memory) < 0 {
			t.Errorf("%d workers request %s, used %s", workers, r.Requests.Memory(), &memory)
		}
		twice := cpu.DeepCopy()
		twice.Add(cpu)
		if r.Limits.Cpu().Cmp(twice) < 0 || r.Limits.Memory().Cmp(memory) <= 0 {
			t.Errorf("%d workers' limits %s and %s leave no room above %s and %s", workers, r.Limits.Cpu(), r.Limits.Memory(), &cpu, &memory)
		}
	}
}

// A set's own size bounds its Job's workers: no more workers than objects, and about one per 64 MiB, so a drill of a
// handful of small objects asks for the resources of one worker and schedules where a large set's Job would not.
func TestAMaterializesWorkersFollowItsSetsSize(t *testing.T) {
	for _, c := range []struct {
		declared, objects int
		bytes             int64
		want              int
	}{
		{0, 0, 0, MaterializeObjectWorkers},            // no counts in the point: the default
		{0, 4943, 136 << 30, MaterializeObjectWorkers}, // a large set: the default
		{32, 4943, 136 << 30, 32},                      // the step's own number
		{0, 9, 2 << 20, 1},                             // a few small objects: one worker
		{0, 3, 10 << 30, 3},                            // fewer objects than workers
		{0, 1000, 300 << 20, 5},                        // about one worker per 64 MiB
	} {
		if got := ObjectWorkersFor(c.declared, MaterializeObjectWorkers, c.objects, c.bytes); got != c.want {
			t.Errorf("%d declared, %d objects, %d bytes: %d workers, want %d", c.declared, c.objects, c.bytes, got, c.want)
		}
	}
	e, restore, cat := materializeEnv(t, "target.replayBucket", targetBucketKeys...)
	cat.objects, cat.objectBytes = 9, 2<<20
	untilMaterialize(t, e, restore, cat)()
	job, err := e.kube.BatchV1().Jobs(restore.GetNamespace()).Get(t.Context(), shortName(string(restore.GetUID()), "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if args := strings.Join(c.Args, " "); !strings.Contains(args, "--object-workers 1 ") {
		t.Fatalf("a small set's Job: %s", args)
	}
	sameBounds(t, "one worker", c.Resources, MaterializeResourcesFor(1))
}
