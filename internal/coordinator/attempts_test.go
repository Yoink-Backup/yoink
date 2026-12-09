package coordinator

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var t0 = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

func at(minutes int) metav1.Time { return metav1.NewTime(t0.Add(time.Duration(minutes) * time.Minute)) }

func stepPod(name string, mutate func(*core.Pod)) core.Pod {
	started := at(0)
	p := core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: at(0)},
		Spec:       core.PodSpec{NodeName: "node-a"},
		Status: core.PodStatus{StartTime: &started,
			InitContainerStatuses: []core.ContainerStatus{
				{Name: "claim", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: at(1)}}},
				{Name: "install", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: at(1)}}},
			},
			ContainerStatuses: []core.ContainerStatus{{Name: "step", State: core.ContainerState{Running: &core.ContainerStateRunning{StartedAt: at(1)}}}},
		},
	}
	if mutate != nil {
		mutate(&p)
	}
	return p
}

func code(c int32) *int32 { return &c }

func TestAnAttemptSaysWhereWhenAndHowItsPodEnded(t *testing.T) {
	for _, c := range []struct {
		name string
		pod  core.Pod
		want api.Attempt
	}{
		{"running", stepPod("p", nil), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0))}},
		{"out of memory", stepPod("p", func(p *core.Pod) {
			p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{
				ExitCode: 137, Signal: 9, Reason: "OOMKilled", FinishedAt: at(5), Message: `{"error":"the step's report"}`}}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), FinishedAt: ptr(at(5)), Container: "step", ExitCode: code(137), Signal: 9, Reason: "OOMKilled"}},
		{"succeeded", stepPod("p", func(p *core.Pod) {
			p.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", FinishedAt: at(3)}}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), FinishedAt: ptr(at(3)), Container: "step", ExitCode: code(0), Reason: "Completed"}},
		{"a failed init container ends it", stepPod("p", func(p *core.Pod) {
			p.Status.InitContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: at(1)}}
			p.Status.InitContainerStatuses[1].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
			p.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), FinishedAt: ptr(at(1)), Container: "claim", ExitCode: code(1), Reason: "Error"}},
		// the claim's own words (its log's last line, which its termination message falls back to, as serve.Main logs a
		// failure): why it refused
		{"a failed claim says why", stepPod("p", func(p *core.Pod) {
			p.Status.InitContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: at(1),
				Message: "starting\n{\"time\":\"2026-12-03T21:25:36Z\",\"level\":\"ERROR\",\"msg\":\"procedure-claim failed\",\"error\":\"step ticket expired at 2026-12-03T20:59:19Z\"}\n"}}
			p.Status.InitContainerStatuses[1].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
			p.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), FinishedAt: ptr(at(1)), Container: "claim", ExitCode: code(1), Reason: "Error",
			Message: "procedure-claim failed: step ticket expired at 2026-12-03T20:59:19Z"}},
		{"an image that cannot be pulled", stepPod("p", func(p *core.Pod) {
			p.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), Container: "step", Reason: "ImagePullBackOff", Message: "Back-off pulling image"}},
		{"evicted", stepPod("p", func(p *core.Pod) {
			p.Status.Phase, p.Status.Reason, p.Status.Message = core.PodFailed, "Evicted", "The node was low on resource: memory."
			p.Status.ContainerStatuses[0].State = core.ContainerState{}
		}), api.Attempt{Pod: "p", Node: "node-a", StartedAt: ptr(at(0)), Reason: "Evicted", Message: "The node was low on resource: memory."}},
		{"not scheduled yet", core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}}, api.Attempt{Pod: "p"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := describe(attemptOf(c.pod)); got != describe(c.want) {
				t.Fatalf("got  %s\nwant %s", got, describe(c.want))
			}
		})
	}
}

func TestAStepKeepsTheAttemptsOfPodsThatAreGoneAndOnlyTheNewest(t *testing.T) {
	prior := []api.Attempt{{Pod: "gone", StartedAt: ptr(at(-10))}}
	got := mergeAttempts(prior, []core.Pod{stepPod("new", nil)})
	if len(got) != 2 || got[0].Pod != "gone" || got[1].Pod != "new" {
		t.Fatalf("a vanished Pod's attempt stays, a new one follows it: %+v", got)
	}
	var pods []core.Pod
	for i := range api.MaxAttempts + 3 {
		pods = append(pods, stepPod(fmt.Sprintf("p%02d", i), func(p *core.Pod) { p.CreationTimestamp = at(i) }))
	}
	got = mergeAttempts(nil, pods)
	if len(got) != api.MaxAttempts || got[0].Pod != "p03" || got[len(got)-1].Pod != fmt.Sprintf("p%02d", api.MaxAttempts+2) {
		t.Fatalf("a step keeps its %d newest attempts: %+v", api.MaxAttempts, got)
	}
}

func TestAJobPastItsDeadlineEndsItsOpenAttempts(t *testing.T) {
	job := &batch.Job{Status: batch.JobStatus{Conditions: []batch.JobCondition{
		{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "DeadlineExceeded", Message: "Job was active longer than specified deadline", LastTransitionTime: at(60)},
	}}}
	got := endAttempts([]api.Attempt{{Pod: "done", FinishedAt: ptr(at(2)), Reason: "Error"}, {Pod: "open", StartedAt: ptr(at(3))}}, job)
	if got[0].Reason != "Error" || got[1].Reason != "DeadlineExceeded" || got[1].Message != "Job was active longer than specified deadline" || !sameTime(got[1].FinishedAt, ptr(at(60))) {
		t.Fatalf("the Job's deadline ends the attempt it stopped, and only that one: %+v", got)
	}
}

func ptr[T any](v T) *T { return &v }

// describe spells an attempt out with its pointers' values.
func describe(a api.Attempt) string {
	exit, started, finished := "-", "-", "-"
	if a.ExitCode != nil {
		exit = fmt.Sprint(*a.ExitCode)
	}
	if a.StartedAt != nil {
		started = a.StartedAt.UTC().Format(time.RFC3339)
	}
	if a.FinishedAt != nil {
		finished = a.FinishedAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("pod=%s node=%s started=%s finished=%s container=%s exit=%s signal=%d reason=%s message=%q",
		a.Pod, a.Node, started, finished, a.Container, exit, a.Signal, a.Reason, a.Message)
}

func sameTime(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(b)
}

// A capture step's record names its Pod, node and start while it runs, and how it ended once its Job failed: the run's
// Pods go with the run, so the record is all that is left of them.
func TestACaptureStepRecordsItsAttemptsAndTimes(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if len(s.Steps) != 1 || s.Steps[0].State != StepReleased || s.Steps[0].StartedAt == nil || s.Steps[0].FinishedAt != nil {
		t.Fatalf("a released step records when it started: %+v", s.Steps)
	}
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := stepPod(job.Name+"-x1", func(p *core.Pod) { p.Namespace, p.Labels = "shop", podLabels(job) })
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if a := e.status().Steps[0].Attempts; len(a) != 1 || a[0].Pod != pod.Name || a[0].Node != "node-a" || a[0].FinishedAt != nil {
		t.Fatalf("a running step records its Pod and node: %+v", a)
	}
	pod.Status.ContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled", FinishedAt: at(5)}}
	if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), &pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s = e.status()
	step := s.Steps[0]
	if s.Phase != PhaseFailed || step.State != StepFailed || step.FinishedAt == nil || len(step.Attempts) != 1 {
		t.Fatalf("the failed step records its end: %+v", s)
	}
	if a := step.Attempts[0]; a.Reason != "OOMKilled" || a.ExitCode == nil || *a.ExitCode != 137 || a.Container != "step" || !sameTime(a.FinishedAt, ptr(at(5))) {
		t.Fatalf("the attempt says the step ran out of memory: %s", describe(a))
	}
}

// A restore test's steps record their Pods: the fetch Job's, the target's service Pods and the restore and verify
// Jobs'.
func TestADrillsStepsRecordTheirAttempts(t *testing.T) {
	e, restore, cat := restoreEnv(t)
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
	status := func() restoreStatus {
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		var s restoreStatus
		_ = api.Decode(b.Object, &s, "status")
		return s
	}
	step := func(name string) api.Step {
		s := status()
		i := slices.IndexFunc(s.Steps, func(x api.Step) bool { return x.Name == name })
		if i < 0 {
			t.Fatalf("no step %s: %+v", name, s.Steps)
		}
		return s.Steps[i]
	}
	reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", FinishedAt: at(2), Message: string(raw)}}}}
	})
	if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	if a := step("fetch").Attempts; len(a) != 1 || a[0].Pod != pod.Name || a[0].Container != "fetch" || a[0].Reason != "Completed" {
		t.Fatalf("the fetch records its Pod: %+v", a)
	}
	target := shortName(uid, "target-postgres")
	tp, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), target, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tp.Spec.NodeName = "node-b"
	tp.Status.ContainerStatuses = []core.ContainerStatus{{Name: "service", State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image"}}}}
	if _, err := e.kube.CoreV1().Pods(ns).Update(t.Context(), tp, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if a := step("target").Attempts; len(a) != 1 || a[0].Pod != target || a[0].Node != "node-b" || a[0].Reason != "ImagePullBackOff" {
		t.Fatalf("the target records its service Pods: %+v", a)
	}
}

// The CRDs cap an attempt's reason and message; a longer one would make the API server refuse the whole status.
func TestAnAttemptsReasonAndMessageFitTheirFields(t *testing.T) {
	long := strings.Repeat("ä", 5000)
	pod := stepPod("p", func(p *core.Pod) {
		p.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: long, Message: long}}
	})
	a := attemptOf(pod)
	if len(a.Reason) > maxAttemptReason || len(a.Message) > maxAttemptMessage || !utf8.ValidString(a.Reason) || !utf8.ValidString(a.Message) ||
		!strings.HasSuffix(a.Message, "…") {
		t.Fatalf("reason %d bytes, message %d bytes", len(a.Reason), len(a.Message))
	}
}

// More Pods than a step keeps attempts of: every pass keeps the same newest ones, in order, so the status stays as it is.
func TestMoreLivePodsThanAttemptsGiveTheSameAttemptsEveryPass(t *testing.T) {
	var pods []core.Pod
	for i := range api.MaxAttempts + 1 {
		pods = append(pods, stepPod(fmt.Sprintf("p%02d", i), func(p *core.Pod) { p.CreationTimestamp, p.Status.StartTime = at(i), ptr(at(i)) }))
	}
	first := mergeAttempts([]api.Attempt{{Pod: "gone", StartedAt: ptr(at(-1))}}, pods)
	second := mergeAttempts(first, pods)
	if fmt.Sprint(podNames(first)) != fmt.Sprint(podNames(second)) || first[0].Pod != "p01" || second[len(second)-1].Pod != fmt.Sprintf("p%02d", api.MaxAttempts) {
		t.Fatalf("first pass %v, second pass %v", podNames(first), podNames(second))
	}
}

func podNames(attempts []api.Attempt) []string {
	var out []string
	for _, a := range attempts {
		out = append(out, a.Pod)
	}
	return out
}

// The Job controller deletes the running Pod of a Job past its deadline and keeps the earlier failed ones: the gone,
// newest attempt stays the last one and survives the cut.
func TestAGoneNewestAttemptStaysLast(t *testing.T) {
	var pods []core.Pod
	for i := range api.MaxAttempts {
		pods = append(pods, stepPod(fmt.Sprintf("p%02d", i), func(p *core.Pod) { p.CreationTimestamp, p.Status.StartTime = at(i), ptr(at(i)) }))
	}
	newest := stepPod("p99", func(p *core.Pod) { p.CreationTimestamp, p.Status.StartTime = at(99), ptr(at(99)) })
	first := mergeAttempts(nil, append(slices.Clone(pods), newest))
	second := mergeAttempts(first, pods) // p99 is gone
	if names := podNames(second); names[len(names)-1] != "p99" || len(names) != api.MaxAttempts || fmt.Sprint(names) != fmt.Sprint(podNames(first)) {
		t.Fatalf("first %v, then %v", podNames(first), names)
	}
}

// A step whose claim refused fails with the claim's own reason, its log's last line, in its message and its attempt's,
// instead of the Job's "backoff limit" alone (an expired ticket after a long Pending had to be inferred from the code).
func TestARefusedClaimLeavesItsReasonInTheStep(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := stepPod(job.Name+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels = "shop", podLabels(job)
		p.Status.InitContainerStatuses[0].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error", FinishedAt: at(1),
			Message: "{\"time\":\"2026-12-03T21:25:36Z\",\"level\":\"ERROR\",\"msg\":\"procedure-claim failed\",\"error\":\"step ticket expired at 2026-12-03T20:59:19Z\"}\n"}}
		p.Status.ContainerStatuses[0].State = core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}
	})
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit"}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	step := e.status().Steps[0]
	if step.State != StepFailed || !strings.Contains(step.Message, "claim: procedure-claim failed: step ticket expired at 2026-12-03T20:59:19Z") {
		t.Fatalf("the step's message: %q", step.Message)
	}
	if a := step.Attempts; len(a) != 1 || a[0].Container != "claim" || a[0].Message != "procedure-claim failed: step ticket expired at 2026-12-03T20:59:19Z" {
		t.Fatalf("the attempt: %+v", a)
	}
}
