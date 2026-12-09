package coordinator

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

const changeTestStepImage = "registry.example/yoink@sha256:" + "5555555555555555555555555555555555555555555555555555555555555555"

// platformImages records the image of every container that runs the platform's program (/yoink) in the Jobs and Pods
// the coordinator creates, by the created object's name.
func platformImages(kube *fake.Clientset) func() map[string][]string {
	var mu sync.Mutex
	seen := map[string][]string{}
	add := func(name string, spec core.PodSpec) {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range append(slices.Clone(spec.InitContainers), spec.Containers...) {
			if len(c.Command) == 1 && c.Command[0] == "/yoink" {
				seen[name] = append(seen[name], c.Image)
			}
		}
	}
	kube.PrependReactor("create", "*", func(a kt.Action) (bool, kruntime.Object, error) {
		switch o := a.(kt.CreateAction).GetObject().(type) {
		case *batch.Job:
			add(o.Name, o.Spec.Template.Spec)
		case *core.Pod:
			add(o.Name, o.Spec)
		}
		return false, nil, nil
	})
	return func() map[string][]string {
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(seen)
	}
}

// onlyImage fails unless every recorded platform container ran image, and some did.
func onlyImage(t *testing.T, seen map[string][]string, image string, want ...string) {
	t.Helper()
	for _, name := range want {
		if len(seen[name]) == 0 {
			t.Fatalf("no platform container of %s was recorded: %v", name, seen)
		}
	}
	for name, images := range seen {
		for _, i := range images {
			if i != image {
				t.Fatalf("%s runs the platform's program from %s, want %s", name, i, image)
			}
		}
	}
}

// A change test's Backup (trigger change-test) runs every container of the platform's program, of its capture steps'
// Jobs and its seal, with the change test's step image, and records before its first step the content digest of the
// procedure, its runtimes and that image as its frozen catalog holds them: the same digest the change tester computes
// from the live procedure.
func TestAChangeTestsBackupCapturesWithItsStepImageAndRecordsItsDigest(t *testing.T) {
	e := newEnv(t)
	images := platformImages(e.kube)
	b := e.get()
	_ = unstructured.SetNestedField(b.Object, "change-test", "spec", "trigger")
	_ = unstructured.SetNestedMap(b.Object, map[string]any{"digest": "sha256:" + strings.Repeat("7", 64), "stepImage": changeTestStepImage}, "spec", "changeTest")
	if _, err := e.platform.Resource(Backups).Namespace("shop").Update(t.Context(), b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile := func(n int) {
		t.Helper()
		for range n {
			if err := e.reconcile(); err != nil {
				t.Fatal(err)
			}
		}
	}
	finish := func(container string, step StepStatus, result any) {
		t.Helper()
		job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), step.Job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"result": result})
		if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: step.Job + "-pod", Labels: podLabels(job)},
			Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(job, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
		if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	// the live procedure and runtime as the change tester reads them
	live := dynfake.NewSimpleDynamicClient(kruntime.NewScheme(), e.reg.catalog.Procedure.DeepCopy(), e.reg.catalog.Runtimes[0].DeepCopy())
	want, err := LiveContentDigest(t.Context(), live, "ClusterBackupProcedure", "shop", "postgres", changeTestStepImage)
	if err != nil {
		t.Fatal(err)
	}
	// the run's record is stored before the Job of its first step exists
	var recorded []RunStatus
	e.kube.PrependReactor("create", "jobs", func(kt.Action) (bool, kruntime.Object, error) {
		recorded = append(recorded, e.status())
		return false, nil, nil
	})
	reconcile(2)
	if len(recorded) == 0 {
		t.Fatal("no step Job was created")
	}
	if s := recorded[0]; s.ProcedureDigest != want || s.StepImage != changeTestStepImage {
		t.Fatalf("before its first step the run records digest %q image %q, want %q %q", s.ProcedureDigest, s.StepImage, want, changeTestStepImage)
	}
	s := e.status()
	finish(fmt.Sprintf("capture-%d", s.Steps[0].Index), s.Steps[0], map[string]any{"stepDigest": s.Steps[0].Digest, "stdout": map[string]any{"path": "/point/database.dump", "bytes": 4711, "digest": "sha256:" + strings.Repeat("f", 64)}, "outputs": map[string]any{"server": "17"}})
	reconcile(3)
	s = e.status()
	finish(fmt.Sprintf("capture-%d", s.Steps[1].Index), s.Steps[1], map[string]any{"stepDigest": s.Steps[1].Digest})
	reconcile(3)
	if s = e.status(); s.Phase != PhaseCaptured || len(s.Steps) != 3 || s.Steps[2].Phase != "seal" {
		t.Fatalf("the run did not start its seal: %+v", s)
	}
	finish("seal", s.Steps[2], map[string]any{"id": "sha256:" + strings.Repeat("9", 64), "run": "20261127t120000z", "bytes": 4800})
	reconcile(1)
	if s = e.status(); s.Phase != PhaseSucceeded || s.Point == nil || s.ProcedureDigest != want || s.StepImage != changeTestStepImage {
		t.Fatalf("the change test's Backup did not seal its point with its record: %+v", s)
	}
	onlyImage(t, images(), changeTestStepImage, s.Steps[0].Job, s.Steps[1].Job, s.Steps[2].Job)
}

// Every Backup records what its steps run with: a Backup that is no change test the coordinator's own image.
func TestABackupRecordsTheCoordinatorsImageAndItsDigest(t *testing.T) {
	e := newEnv(t)
	images := platformImages(e.kube)
	for range 2 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	own := e.runner().PlatformImage
	want, err := catalogContentDigest(e.reg.catalog, own)
	if err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.StepImage != own || s.ProcedureDigest != want || len(s.Steps) != 1 {
		t.Fatalf("recorded digest %q image %q, want %q %q", s.ProcedureDigest, s.StepImage, want, own)
	}
	onlyImage(t, images(), own, e.status().Steps[0].Job)
}

// A change test of Sealed points tests a restore of the point its Backup just captured: the fetch, the target's
// isolation check and the restore and verify steps run the platform's program from the step image, and the restore test
// records the digest of the point's frozen procedure and runtimes with that image.
func TestASealedChangeTestsDrillRunsItsStepImageAndRecordsItsDigest(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	images := platformImages(e.kube)
	_ = unstructured.SetNestedMap(restore.Object, map[string]any{"digest": "sha256:" + strings.Repeat("7", 64), "stepImage": changeTestStepImage}, "spec", "changeTest")
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	spec, _, _ := unstructured.NestedMap(c.Procedure.Object, "spec")
	var runtimes []contentdigest.Object
	for _, rt := range c.Runtimes {
		rtSpec, _, _ := unstructured.NestedMap(rt.Object, "spec")
		runtimes = append(runtimes, contentdigest.Object{Kind: rt.GetKind(), Name: rt.GetName(), Spec: rtSpec})
	}
	want, err := contentdigest.Of(contentdigest.Object{Kind: "ClusterBackupProcedure", Name: "postgres", Spec: spec}, runtimes, changeTestStepImage)
	if err != nil {
		t.Fatal(err)
	}
	d := drillRun{t, e, restore, cat}
	d.pass()
	s := d.status()
	if s.Phase != api.Succeeded || s.ProcedureDigest != want || s.StepImage != changeTestStepImage {
		t.Fatalf("the restore test recorded phase %s digest %q image %q, want %q %q", s.Phase, s.ProcedureDigest, s.StepImage, want, changeTestStepImage)
	}
	uid := string(restore.GetUID())
	onlyImage(t, images(), changeTestStepImage, shortName(uid, "fetch"), shortName(uid, "target-postgres"), shortName(uid, "r1"), shortName(uid, "v1"))
}

// A restore test of a Sealed point that is no change test runs the coordinator's own image and records it with its
// digest.
func TestASealedDrillRecordsTheCoordinatorsImage(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	images := platformImages(e.kube)
	d := drillRun{t, e, restore, cat}
	d.pass()
	own := e.runner().PlatformImage
	if s := d.status(); s.Phase != api.Succeeded || s.StepImage != own || s.ProcedureDigest == "" {
		t.Fatalf("the restore test recorded phase %s digest %q image %q", s.Phase, s.ProcedureDigest, s.StepImage)
	}
	onlyImage(t, images(), own, shortName(string(restore.GetUID()), "fetch"))
}
