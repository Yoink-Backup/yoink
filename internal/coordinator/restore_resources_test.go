package coordinator

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/enrollment"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func bounds(cpuRequest, memoryRequest, cpuLimit, memoryLimit string) core.ResourceRequirements {
	return core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse(cpuRequest), core.ResourceMemory: resource.MustParse(memoryRequest)},
		Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse(cpuLimit), core.ResourceMemory: resource.MustParse(memoryLimit)},
	}
}

func sameBounds(t *testing.T, what string, got, want core.ResourceRequirements) {
	t.Helper()
	for _, list := range []struct{ got, want core.ResourceList }{{got.Requests, want.Requests}, {got.Limits, want.Limits}} {
		if len(list.got) != len(list.want) {
			t.Fatalf("%s: %v, want %v", what, got, want)
		}
		for name, q := range list.want {
			if g := list.got[name]; g.Cmp(q) != 0 {
				t.Fatalf("%s: %v, want %v", what, got, want)
			}
		}
	}
}

// A restore test runs its target service and its steps at the sizes the point's frozen catalog declares: the target at
// its ClusterRecoveryService's resources as they were frozen, whatever the live declaration says now, and a restore
// step at its procedure action's; the fetch worker keeps its own fixed size.
func TestADrillRunsItsTargetAndStepsAtTheFrozenSizes(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(cat.raw, &c); err != nil {
		t.Fatal(err)
	}
	restoreStep := map[string]any{
		"bind": "targetWriter", "stdin": map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore", "--dbname=$(target.database)"},
		"resources": map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "128Mi"}, "limits": map[string]any{"cpu": "1", "memory": "768Mi"}},
	}
	_ = unstructured.SetNestedSlice(c.Procedure.Object, []any{restoreStep}, "spec", "actions", "restore")
	live, err := e.platform.Resource(RecoveryServices).Get(t.Context(), "source-compatible-postgres", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	frozen := live.DeepCopy()
	_ = unstructured.SetNestedMap(frozen.Object, map[string]any{
		"requests": map[string]any{"cpu": "100m", "memory": "256Mi"}, "limits": map[string]any{"cpu": "1", "memory": "1Gi"},
	}, "spec", "resources")
	c.RecoveryServices = []*unstructured.Unstructured{frozen}
	if cat.raw, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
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
	}
	complete := func(job, container string, result any) {
		t.Helper()
		j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"result": result})
		if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job + "-pod", Labels: podLabels(j)},
			Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
		if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	fetch, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "fetch worker", fetch.Spec.Template.Spec.Containers[0].Resources, TransferResources)
	complete(fetch.Name, "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	reconcile()
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "target service", pod.Spec.Containers[0].Resources, bounds("100m", "256Mi", "1", "1Gi"))
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	step, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "restore step", stepResources(step, "restore-1"), bounds("100m", "128Mi", "1", "768Mi"))
	if *step.Spec.Suspend {
		t.Fatal("the dispatcher refused the step at its declared size")
	}
	// the verify step declares none and keeps the coordinator's default
	complete(step.Name, "step", map[string]any{"stepDigest": planDigestOf(t, e, ns, step.Name)})
	reconcile()
	verify, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "v1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "verify step", stepResources(verify, "verify-1"), e.runner().StepResources)
}

// A point sealed before catalogs froze their recovery services has none in its catalog: its restore test reads the live
// declaration, as before.
func TestADrillOfAnOlderPointReadsTheLiveRecoveryService(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	live, err := e.platform.Resource(RecoveryServices).Get(t.Context(), "source-compatible-postgres", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedMap(live.Object, map[string]any{"requests": map[string]any{"cpu": "750m", "memory": "640Mi"}, "limits": map[string]any{"memory": "640Mi"}}, "spec", "resources")
	if _, err := e.platform.Resource(RecoveryServices).Update(t.Context(), live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	ns, uid := "shop", string(restore.GetUID())
	r := e.runner()
	r.Catalogs = cat
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err := r.ReconcileRestore(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "fetch"), metav1.GetOptions{})
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: j.Name + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	b, _ = e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	if err := r.ReconcileRestore(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "live target service", pod.Spec.Containers[0].Resources, core.ResourceRequirements{
		Requests: core.ResourceList{core.ResourceCPU: resource.MustParse("750m"), core.ResourceMemory: resource.MustParse("640Mi")},
		Limits:   core.ResourceList{core.ResourceMemory: resource.MustParse("640Mi")},
	})
}

func planDigestOf(t *testing.T, e *env, ns, job string) string {
	t.Helper()
	cm, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(stepPlan(cm))))
}

// stepResources are the resources of a step Job's container of the step.
func stepResources(job *batch.Job, step string) core.ResourceRequirements {
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == step {
			return c.Resources
		}
	}
	return core.ResourceRequirements{}
}
