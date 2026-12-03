package coordinator

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

// bucketRegistrations is the fixture's registrations, whose DataSet also takes the Bucket "blobs" as its input.
type bucketRegistrations struct {
	*registrations
	bucket *unstructured.Unstructured
}

func (f *bucketRegistrations) BindingSource(ctx context.Context, namespace, apiVersion, kind, name string, uid types.UID) (*unstructured.Unstructured, error) {
	if kind == "Bucket" && name == "blobs" && namespace == "shop" && uid == f.bucket.GetUID() {
		return f.bucket, nil
	}
	return f.registrations.BindingSource(ctx, namespace, apiVersion, kind, name, uid)
}

// objectSetFixture is the fixture with the versionedObjectSet artifact blobs of its input Bucket blobs, read by the
// capture binding sourceBucket with the grant read-object-versions, and a Backup whose capture is done.
func objectSetFixture(t *testing.T, bindings map[string]any) (*Runner, *fake.Clientset, func() *unstructured.Unstructured) {
	t.Helper()
	reg, platformObjects, backup := fixture()
	bucket := object("platform.example/v1", "Bucket", "shop", "blobs", map[string]any{})
	spec := reg.catalog.Procedure.Object["spec"].(map[string]any)
	spec["inputTypes"] = map[string]any{"blobs": map[string]any{"apiVersion": "platform.example/v1", "kind": "Bucket"}}
	spec["captureBindings"] = bindings
	spec["artifacts"].(map[string]any)["blobs"] = map[string]any{"type": "versionedObjectSet", "inventory": "/point/inventory/objects.json", "source": "blobs"}
	reg.catalog.DataSet.Object["spec"].(map[string]any)["inputs"] = map[string]any{"blobs": map[string]any{"apiVersion": "platform.example/v1", "kind": "Bucket", "name": "blobs"}}
	reg.catalog.Inputs = map[string]enrollment.InputPin{"blobs": {UID: bucket.GetUID(), ResourceVersion: "1"}}
	backup.Object["status"] = map[string]any{"phase": PhaseCaptured, "catalog": ""}
	grant := object(g, "ClusterBackupGrant", "", "read-object-versions", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Bucket", "secret": map[string]any{"nameFrom": "metadata.name", "suffix": "-readonly"},
		"keys": []any{"endpoint", "region", "bucket", "access-key-id", "secret-access-key"},
	}}})
	format := object(g, "ClusterBindingFormat", "", "s3-reader", map[string]any{"env": map[string]any{"AWS_ACCESS_KEY_ID": "access-key-id"}})
	kube := fake.NewClientset(&core.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "blobs-readonly"},
		Data: map[string][]byte{"endpoint": []byte("https://s3.example"), "region": []byte("region-1"), "bucket": []byte("blobs-src"),
			"access-key-id": []byte("reader"), "secret-access-key": []byte("secret"), "other": []byte("not granted")},
	})
	assignUIDs(kube)
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Restores: "RestoreList", Grants: "ClusterBackupGrantList", Formats: "ClusterBindingFormatList", api.BackupTiers: "BackupTierList", api.DataSets: "DataSetList",
	}, append(platformObjects, grant, format)...)
	r := &Runner{
		Cluster: "east", Kube: kube, Platform: platform, Registrations: &bucketRegistrations{reg, bucket}, Journal: "yoink-journal",
		PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), RunVolume: resource.MustParse("1Gi"),
		Broker: "http://broker", StepDeadline: time.Hour, Now: time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	current := func() *unstructured.Unstructured {
		b, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), backup.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return r, kube, current
}

func sourceBucketBinding() map[string]any {
	return map[string]any{
		"sourceReader": map[string]any{"from": "subjectRef", "grantRef": "database-backup-reader", "configRef": "libpq-environment"},
		"sourceBucket": map[string]any{"from": "inputs.blobs", "grantRef": "read-object-versions", "configRef": "s3-reader"},
	}
}

func TestASealOfAnObjectSetGetsAJobOwnedCopyOfTheSourcesReadOnlyKey(t *testing.T) {
	r, kube, current := objectSetFixture(t, sourceBucketBinding())
	for range 3 {
		if err := r.Reconcile(t.Context(), current()); err != nil {
			t.Fatal(err)
		}
	}
	var s RunStatus
	if err := api.Decode(current().Object, &s, "status"); err != nil {
		t.Fatal(err)
	}
	if len(s.Steps) != 1 || s.Steps[0].Phase != "seal" {
		t.Fatalf("the seal did not start: %+v", s)
	}
	name := s.Steps[0].Job
	cm, err := kube.CoreV1().ConfigMaps("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var sets []SealObjectSet
	if err := json.Unmarshal([]byte(cm.Data["objectsets.json"]), &sets); err != nil || len(sets) != 1 ||
		sets[0] != (SealObjectSet{Artifact: "blobs", Inventory: "inventory/objects.json", Credentials: "/run/yoink/object-sets/blobs"}) {
		t.Fatalf("the seal must name each object set, its inventory and its credential directory: %q %v", cm.Data["objectsets.json"], err)
	}
	job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := kube.CoreV1().Secrets("shop").Get(t.Context(), name+"-objects-0", metav1.GetOptions{})
	if err != nil || len(secret.Data) != 5 || secret.Data["other"] != nil || secret.OwnerReferences[0].UID != job.UID {
		t.Fatalf("the seal Job's own copy of exactly the granted keys: %+v %v", secret, err)
	}
	mounted := false
	for _, v := range job.Spec.Template.Spec.Volumes {
		mounted = mounted || (v.Secret != nil && v.Secret.SecretName == name+"-objects-0")
	}
	readOnly := false
	for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		readOnly = readOnly || (m.MountPath == "/run/yoink/object-sets/blobs" && m.ReadOnly)
	}
	if !mounted || !readOnly {
		t.Fatal("the seal Job must mount the credential read-only at its directory")
	}
	// the seal ends: its credential copy goes with it
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{})
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"id": "sha256:" + strings.Repeat("9", 64), "run": "20261127t120000z", "bytes": 1}})
	if _, err := kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name + "-pod", Labels: podLabels(job)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "seal", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(t.Context(), current()); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Secrets("shop").Get(t.Context(), name+"-objects-0", metav1.GetOptions{}); err == nil {
		t.Fatal("the seal's credential copy must end with the seal")
	}
}

func TestAnObjectSetWithoutExactlyOneBindingOfItsSourceFailsTheRun(t *testing.T) {
	for name, bindings := range map[string]map[string]any{
		"none": {"sourceReader": map[string]any{"from": "subjectRef", "grantRef": "database-backup-reader", "configRef": "libpq-environment"}},
		"two": {
			"sourceReader": map[string]any{"from": "subjectRef", "grantRef": "database-backup-reader", "configRef": "libpq-environment"},
			"a":            map[string]any{"from": "inputs.blobs", "grantRef": "read-object-versions", "configRef": "s3-reader"},
			"b":            map[string]any{"from": "inputs.blobs", "grantRef": "other", "configRef": "s3-reader"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, current := objectSetFixture(t, bindings)
			for range 3 {
				if err := r.Reconcile(t.Context(), current()); err != nil {
					t.Fatal(err)
				}
			}
			var s RunStatus
			if err := api.Decode(current().Object, &s, "status"); err != nil {
				t.Fatal(err)
			}
			if s.Phase != PhaseFailed || s.Reason != string(failure.InvalidDeclaration) {
				t.Fatalf("want an InvalidDeclaration failure, got %+v", s)
			}
		})
	}
}

// A seal whose object set's credential cannot be granted ends without a seal Job and without any credential copy: a
// grant that does not resolve fails the run before the Job exists, and a Secret that lacks a granted key removes the Job
// and the copies already made.
func TestASealWhoseObjectSetCannotBeGrantedLeavesNoJobAndNoCredential(t *testing.T) {
	for name, breakIt := range map[string]func(*Runner, *fake.Clientset){
		"unresolved grant": func(r *Runner, _ *fake.Clientset) {
			_ = r.Platform.Resource(Formats).Delete(t.Context(), "s3-reader", metav1.DeleteOptions{})
		},
		"missing key": func(_ *Runner, kube *fake.Clientset) {
			s, _ := kube.CoreV1().Secrets("shop").Get(t.Context(), "blobs-readonly", metav1.GetOptions{})
			delete(s.Data, "bucket")
			_, _ = kube.CoreV1().Secrets("shop").Update(t.Context(), s, metav1.UpdateOptions{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, kube, current := objectSetFixture(t, sourceBucketBinding())
			breakIt(r, kube)
			for range 3 {
				if err := r.Reconcile(t.Context(), current()); err != nil {
					t.Fatal(err)
				}
			}
			var s RunStatus
			if err := api.Decode(current().Object, &s, "status"); err != nil {
				t.Fatal(err)
			}
			if s.Phase != PhaseFailed {
				t.Fatalf("want a failed run, got %+v", s)
			}
			jobs, _ := kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{})
			if len(jobs.Items) != 0 {
				t.Fatalf("a seal that cannot be granted must not keep its Job: %d", len(jobs.Items))
			}
			secrets, _ := kube.CoreV1().Secrets("shop").List(t.Context(), metav1.ListOptions{})
			for _, sec := range secrets.Items {
				if strings.Contains(sec.Name, "-objects-") {
					t.Fatalf("a credential copy outlived the failed seal: %s", sec.Name)
				}
			}
		})
	}
}

// stopSeal starts the fixture's seal and then asks for the Backup's stop; it returns the seal Job's name.
func stopSeal(t *testing.T, r *Runner, current func() *unstructured.Unstructured, before func(job string)) string {
	t.Helper()
	for range 3 {
		if err := r.Reconcile(t.Context(), current()); err != nil {
			t.Fatal(err)
		}
	}
	var s RunStatus
	if err := api.Decode(current().Object, &s, "status"); err != nil || len(s.Steps) != 1 || s.Steps[0].Phase != "seal" || s.Steps[0].State != StepReleased {
		t.Fatalf("the seal must run: %+v %v", s, err)
	}
	job := s.Steps[0].Job
	if before != nil {
		before(job)
	}
	b := current()
	_ = unstructured.SetNestedField(b.Object, map[string]any{"requestedBy": "oidc:jdoe", "reason": "duplicate"}, "spec", "stop")
	if _, err := r.Platform.Resource(Backups).Namespace("shop").Update(t.Context(), b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	return job
}

// A stop of a Backup whose seal runs ends the run: the seal Job and its credential copies go, no point is recorded and
// no new seal Job is made. The objects the seal stored stay in the repository for the next run to reuse.
func TestAStopWhileTheSealRunsEndsTheRunWithoutAPoint(t *testing.T) {
	r, kube, current := objectSetFixture(t, sourceBucketBinding())
	job := stopSeal(t, r, current, nil)
	for range 2 {
		if err := r.Reconcile(t.Context(), current()); err != nil {
			t.Fatal(err)
		}
	}
	var s RunStatus
	if err := api.Decode(current().Object, &s, "status"); err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseStopped || s.Reason != string(failure.Stopped) || s.Point != nil || s.FinishedAt == nil {
		t.Fatalf("the run is stopped without a point: %+v", s)
	}
	if st := s.Steps[0]; st.State != StepStopped || st.Message != "stopped by oidc:jdoe" {
		t.Fatalf("the seal step ends as stopped: %+v", st)
	}
	if jobs, _ := kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Fatalf("the seal Job is removed and not made again: %d Jobs", len(jobs.Items))
	}
	if _, err := kube.CoreV1().Secrets("shop").Get(t.Context(), job+"-objects-0", metav1.GetOptions{}); err == nil {
		t.Fatal("the seal's credential copy ends with the stop")
	}
	if _, err := kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), runVolumeName(current()), metav1.GetOptions{}); err == nil {
		t.Fatal("the run volume is removed")
	}
}

// A seal whose Job finished before the stop was seen has committed its point already: the run records that point
// rather than claiming it was stopped.
func TestAStopAfterTheSealCommittedRecordsThePoint(t *testing.T) {
	r, kube, current := objectSetFixture(t, sourceBucketBinding())
	stopSeal(t, r, current, func(name string) {
		job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
		_, _ = kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{})
		raw, _ := json.Marshal(map[string]any{"result": map[string]any{"id": "sha256:" + strings.Repeat("9", 64), "run": "20261127t120000z", "bytes": 1}})
		if _, err := kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name + "-pod", Labels: podLabels(job)},
			Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "seal", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	})
	if err := r.Reconcile(t.Context(), current()); err != nil {
		t.Fatal(err)
	}
	var s RunStatus
	if err := api.Decode(current().Object, &s, "status"); err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseSucceeded || s.Point == nil {
		t.Fatalf("a committed point is recorded: %+v", s)
	}
}

// An object set's procedure names how many of its objects the seal stores at once: the seal Job gets that many workers
// and the resources they need.
func TestAnObjectSetsWorkersSizeItsSeal(t *testing.T) {
	r, kube, current := objectSetFixture(t, sourceBucketBinding())
	spec := r.Registrations.(*bucketRegistrations).catalog.Procedure.Object["spec"].(map[string]any)
	spec["artifacts"].(map[string]any)["blobs"].(map[string]any)["workers"] = int64(16)
	for range 3 {
		if err := r.Reconcile(t.Context(), current()); err != nil {
			t.Fatal(err)
		}
	}
	var s RunStatus
	if err := api.Decode(current().Object, &s, "status"); err != nil || len(s.Steps) != 1 {
		t.Fatalf("the seal did not start: %+v %v", s, err)
	}
	job, err := kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	if !strings.Contains(strings.Join(c.Args, " "), "--object-workers 16") {
		t.Fatalf("the seal moves 16 objects at once: %v", c.Args)
	}
	sameBounds(t, "seal of 16 workers", c.Resources, SealResourcesFor(16))
}

// A seal's object workers mostly wait on the source and the repository: measured 2026-11-30 in a cluster of 4-CPU
// nodes, 16 workers used 0.23 CPUs and about 2 GiB. A seal's requests follow that, so even 32 workers fit a node, and
// its memory requests hold what 16 used.
func TestASealsRequestsFollowWhatItsWorkersUse(t *testing.T) {
	sixteen, thirtyTwo := SealResourcesFor(16), SealResourcesFor(32)
	if sixteen.Requests.Cpu().Cmp(resource.MustParse("230m")) < 0 || sixteen.Requests.Cpu().Cmp(resource.MustParse("500m")) > 0 {
		t.Errorf("16 workers request %s CPU, used 230m", sixteen.Requests.Cpu())
	}
	if sixteen.Requests.Memory().Cmp(resource.MustParse("2Gi")) < 0 || sixteen.Limits.Memory().Cmp(*sixteen.Requests.Memory()) <= 0 {
		t.Errorf("16 workers request %s and limit %s, used 2Gi", sixteen.Requests.Memory(), sixteen.Limits.Memory())
	}
	if thirtyTwo.Requests.Cpu().Cmp(resource.MustParse("1")) >= 0 {
		t.Errorf("32 workers request %s CPU: a seal must fit a 4-CPU node", thirtyTwo.Requests.Cpu())
	}
}
