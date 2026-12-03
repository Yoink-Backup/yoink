package web

import (
	"slices"
	"testing"
	"time"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestRunPageListsPodsOncePerGroupedJobPerRequest(t *testing.T) {
	run := statusview.Run{Namespace: "demo", UID: "run", Engine: statusview.EngineProcedure, DataSet: "orders",
		Steps: []statusview.RunStep{{Key: "restore"}, {Key: "verify"}}}
	controller := true
	job := &batch.Job{ObjectMeta: meta.ObjectMeta{Name: "attempt", Namespace: run.Namespace, UID: "job",
		Labels: map[string]string{labelRun: run.UID}, OwnerReferences: []meta.OwnerReference{{UID: "run", Controller: &controller}}}}
	job.Spec.Template.Spec.InitContainers = []core.Container{
		{Name: "restore", Args: []string{"procedure-step"}},
		{Name: "verify", Args: []string{"procedure-step"}},
	}
	client := fake.NewClientset(job)
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme())
	for request := 1; request <= 2; request++ {
		if request == 2 {
			pod := &core.Pod{ObjectMeta: meta.ObjectMeta{Name: "attempt-pod", Namespace: run.Namespace,
				Labels:          map[string]string{"batch.kubernetes.io/controller-uid": string(job.UID)},
				OwnerReferences: []meta.OwnerReference{{UID: job.UID, Controller: &controller}}}, Spec: job.Spec.Template.Spec}
			pod.Spec.Containers = []core.Container{{Name: "finish"}}
			if _, err := client.CoreV1().Pods(run.Namespace).Create(t.Context(), pod, meta.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		page := runPage{Run: runView{Run: run}}
		page.complete(t.Context(), client, dyn, nil)
		for _, step := range page.Phases[0].Steps {
			if request == 1 && !step.PodsGone {
				t.Fatalf("step %s missed the Job's empty Pod list", step.Key)
			}
			if request == 2 && (step.LogPod != "attempt-pod" || step.LogContainer != step.Key) {
				t.Fatalf("step %s read logs from %s/%s", step.Key, step.LogPod, step.LogContainer)
			}
		}
		lists := 0
		for _, a := range client.Actions() {
			if a.Matches("list", "pods") {
				lists++
			}
		}
		if lists != request {
			t.Fatalf("after %d requests: listed Pods %d times", request, lists)
		}
	}
}

func TestRunPageCombinesRecordedAttemptsWithLivePods(t *testing.T) {
	when := func(second int64) *meta.Time {
		t := meta.NewTime(time.Unix(second, 0))
		return &t
	}
	job := batch.Job{ObjectMeta: meta.ObjectMeta{UID: "job"}}
	client := fake.NewClientset()
	var pods []core.Pod
	for i, name := range []string{"older-live", "recorded", "retry"} {
		pods = append(pods, core.Pod{ObjectMeta: meta.ObjectMeta{Name: name, Namespace: "shop"},
			Spec: core.PodSpec{Containers: []core.Container{{Name: "capture"}}},
			Status: core.PodStatus{StartTime: when(int64(i + 2)), ContainerStatuses: []core.ContainerStatus{
				{Name: "capture", State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
			}}})
	}
	step := stepView{Attempts: []attemptView{
		{Pod: "deleted", Started: when(1)}, {Pod: "recorded", Started: when(3), Message: "recorded detail"},
	}}
	step.attempts(t.Context(), jobPods{client: client.CoreV1().Pods("shop"), listed: map[types.UID][]core.Pod{"job": pods}}, []batch.Job{job})
	var names []string
	for _, a := range step.Attempts {
		names = append(names, a.Pod)
	}
	if !slices.Equal(names, []string{"deleted", "older-live", "recorded", "retry"}) {
		t.Fatalf("attempt rows: %v", names)
	}
	if step.Attempts[2].Message != "recorded detail" || step.Attempts[3].Word != "Running" || step.LogPod != "retry" {
		t.Fatalf("attempts %+v, log Pod %q", step.Attempts, step.LogPod)
	}
}

func TestRunLogLinkUsesKnownPodsAfterTheJobsAreGone(t *testing.T) {
	started := meta.NewTime(time.Unix(100, 0))
	run := statusview.Run{Name: "orders-backup", Resource: "Backup", Cluster: "east", Namespace: "shop", UID: "run",
		Engine: statusview.EngineProcedure, DataSet: "orders", Started: &started,
		Steps: []statusview.RunStep{
			{Key: "capture-1", Attempts: []api.Attempt{{Pod: "group-pod"}}},
			{Key: "capture-2", Attempts: []api.Attempt{{Pod: "group-pod"}, {Pod: "retry-pod"}}},
		}}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypes(archive.GroupVersion, &archive.StepLog{}, &archive.StepLogList{})
	kept := &archive.StepLog{ObjectMeta: meta.ObjectMeta{Name: "first-log", Namespace: "shop", Labels: map[string]string{archive.LabelRun: "run"}},
		Spec: archive.StepLogSpec{Step: "capture-1", Pod: "archived-pod"}}
	dyn := dynfake.NewSimpleDynamicClient(scheme, kept)
	explore := &LogExplore{Origin: "https://grafana.example", DataSource: "logs"}
	page := runPage{Run: runView{Run: run}}
	page.complete(t.Context(), fake.NewClientset(), dyn, explore)
	want := explore.explore(`{cluster_name="east",namespace="shop",pod=~"archived-pod|group-pod|retry-pod"}`, "40000", "now")
	if page.ArchivedLogs != want {
		t.Fatalf("Grafana link after cleanup: %s, want %s", page.ArchivedLogs, want)
	}
}

func TestStepTimingAfterJobCleanup(t *testing.T) {
	start, end := meta.NewTime(time.Unix(100, 0)), meta.NewTime(time.Unix(105, 0))
	earlier, later := meta.NewTime(time.Unix(98, 0)), meta.NewTime(time.Unix(108, 0))
	firstEnd, retryStart := meta.NewTime(time.Unix(101, 0)), meta.NewTime(time.Unix(103, 0))
	attempts := []api.Attempt{{Pod: "first", StartedAt: &start, FinishedAt: &firstEnd},
		{Pod: "retry", StartedAt: &retryStart, FinishedAt: &end}}
	run := statusview.Run{Namespace: "demo", UID: "run", Engine: statusview.EngineProcedure, DataSet: "orders",
		Steps: []statusview.RunStep{
			{State: api.Succeeded, Attempts: attempts},
			{State: api.Succeeded, Started: &earlier, Attempts: attempts},
			{State: api.Succeeded, Finished: &later, Attempts: attempts},
			{State: api.Running, Attempts: attempts},
			{State: api.Failed, Started: &start},
		}}
	page := runPage{Run: runView{Run: run}}
	page.complete(t.Context(), fake.NewClientset(), dynfake.NewSimpleDynamicClient(runtime.NewScheme()), nil)
	steps := page.Phases[0].Steps
	for i, want := range []string{"5 s", "7 s", "8 s"} {
		if got := steps[i].Took(); got != want {
			t.Errorf("step %d duration %q, want %q", i, got, want)
		}
	}
	if steps[3].Since() == nil || !steps[3].Since().Equal(&start) {
		t.Error("running retry did not retain its elapsed clock")
	}
	if got := steps[4].Took(); got != "" {
		t.Errorf("failed step with no finish time shows duration %q", got)
	}
}
