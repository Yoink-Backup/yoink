package coordinator

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kt "k8s.io/client-go/testing"
)

// A kept log is its beginning and its end, at most archive.MaxLog bytes with the cut marked between them, in valid
// UTF-8, and says how much the container wrote.
func TestAKeptLogKeepsItsHeadAndTail(t *testing.T) {
	short := "connecting\nFATAL: password authentication failed\n"
	if got, original, err := keptLog(strings.NewReader(short), archive.MaxLog); err != nil || got != short || original != int64(len(short)) {
		t.Fatalf("a short log stays whole: %q %d %v", got, original, err)
	}
	long := "first line\n" + strings.Repeat("x", 3*archive.MaxLog) + "\nthe last line"
	got, original, err := keptLog(strings.NewReader(long), archive.MaxLog)
	if err != nil || len(got) > archive.MaxLog || original != int64(len(long)) || !strings.HasPrefix(got, "first line\n") ||
		!strings.HasSuffix(got, "the last line") || !strings.Contains(got, "bytes cut") {
		t.Fatalf("%d bytes of %d, %v: %q…%q", len(got), original, err, got[:min(len(got), 40)], got[max(0, len(got)-40):])
	}
	// invalid bytes become U+FFFD, three bytes each, and the kept log still fits
	invalid := strings.Repeat("\xff", 3*archive.MaxLog)
	got, _, err = keptLog(strings.NewReader(invalid), archive.MaxLog)
	if err != nil || len(got) > archive.MaxLog || !utf8.ValidString(got) || !strings.Contains(got, "bytes cut") {
		t.Fatalf("%d bytes, valid %v, %v", len(got), utf8.ValidString(got), err)
	}
	if got, _, _ := keptLog(strings.NewReader("a\xffb"), archive.MaxLog); got != "a�b" {
		t.Fatalf("a short invalid log: %q", got)
	}
}

func TestKeptLogPreservesTheEntireLogAtTheArchiveLimit(t *testing.T) {
	line := strings.Repeat("x", archive.MaxLog-1) + "\n"
	got, original, err := keptLog(strings.NewReader(line), archive.MaxLog)
	if err != nil || original != int64(len(line)) || got != line {
		t.Fatalf("kept %d of %d bytes, original=%d, err=%v", len(got), len(line), original, err)
	}
}

func TestValidSuffixCountsSourceBytesAcrossInvalidUTF8(t *testing.T) {
	got, consumed := validSuffix([]byte("前ab\xffé界"), len("b�é界"))
	if got != "b�é界" || consumed != len("b\xffé界") {
		t.Fatalf("suffix %q from %d source bytes", got, consumed)
	}
}

func BenchmarkKeptShortLog(b *testing.B) {
	const line = "database restore complete\n"
	b.ReportAllocs()
	for b.Loop() {
		_, _, _ = keptLog(strings.NewReader(line), archive.MaxLog)
	}
}

type fragmentedLogReader struct {
	*strings.Reader
	fragment int
}

func (r fragmentedLogReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(len(p), r.fragment)])
}

func TestKeptLogCutIsIndependentOfReadSize(t *testing.T) {
	const limit = 257
	const half = (limit - cutRoom) / 2
	log := strings.Repeat("0123456789abcdef\n", 300)
	want := log[:half] + "\n[… " + strconv.Itoa(len(log)-2*half) + " bytes cut …]\n" + log[len(log)-half:]
	for _, fragment := range []int{1, 13, 128, 4096} {
		got, original, err := keptLog(fragmentedLogReader{strings.NewReader(log), fragment}, limit)
		if got != want || original != int64(len(log)) || err != nil {
			t.Fatalf("fragment %d kept %q from %d bytes, err=%v", fragment, got, original, err)
		}
	}
}

func BenchmarkKeptLongLog(b *testing.B) {
	log := strings.Repeat("tool output line\n", archive.MaxLog/4)
	for _, fragment := range []int{128, 32 << 10} {
		b.Run(strconv.Itoa(fragment), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _, err := keptLog(fragmentedLogReader{strings.NewReader(log), fragment}, archive.MaxLog)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// stepLogs are the StepLogs the coordinator created through the API.
func stepLogs(t *testing.T, e *env) []archive.StepLog {
	t.Helper()
	var logs []archive.StepLog
	for _, a := range e.platform.Actions() {
		if a.GetVerb() != "create" || a.GetResource() != archive.StepLogs {
			continue
		}
		var l archive.StepLog
		o := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
		if err := kruntime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &l); err != nil {
			t.Fatal(err)
		}
		if a.GetNamespace() != l.Namespace {
			t.Fatalf("created in %s, not its own namespace %s", a.GetNamespace(), l.Namespace)
		}
		logs = append(logs, l)
	}
	return logs
}

// A capture step's tool log outlives its Pod: the coordinator creates a StepLog of the attempt in the Backup's
// namespace through the archive API.
func TestACaptureStepsLogIsKeptWithTheRun(t *testing.T) {
	e := newEnv(t)
	endCapture(t, e, core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
		&api.StepReport{Error: "native command exited with code 1", Class: "ToolFailed"}, true)
	a := e.status().Steps[0].Attempts[0]
	b, _ := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	uid := string(b.GetUID())
	logs := stepLogs(t, e)
	if len(logs) != 1 {
		t.Fatalf("%d step logs: %+v", len(logs), logs)
	}
	l := logs[0]
	want := archive.StepLogSpec{Run: archive.RunReference{Kind: "Backup", Name: e.backup, UID: uid}, Step: "capture-1", Pod: a.Pod,
		Node: "node-a", Container: "capture-1", Bytes: int64(len("fake logs")), Original: int64(len("fake logs"))}
	if l.Name != archive.Name(uid, "capture-1", a.Pod) || l.Namespace != "shop" || l.Log != "fake logs" || l.Spec != want ||
		l.Labels[archive.LabelRun] != uid || l.Labels[archive.LabelStep] != "capture-1" || l.Labels[archive.LabelAttempt] != a.Pod ||
		len(l.OwnerReferences) != 0 || l.APIVersion != archive.GroupVersion.String() || l.Kind != "StepLog" {
		t.Fatalf("kept log %+v", l)
	}
}

// A target service's log is kept before the coordinator removes the target, so a failed restore test can still be
// diagnosed.
func TestATargetsLogIsKeptBeforeItIsRemoved(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	fetch := shortName(uid, "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	_, _ = e.kube.CoreV1().Pods(ns).Create(t.Context(), &pod, metav1.CreateOptions{})
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	e.now = e.now.Add(time.Hour) // the target never got ready
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	attempts := stepAttempts(s, "target")
	if s.Phase != api.Failed || len(attempts) != 1 {
		t.Fatalf("the target's attempts: %+v", s.Steps)
	}
	logs := stepLogs(t, e)
	if len(logs) != 1 || logs[0].Name != archive.Name(uid, "target", attempts[0].Pod) || logs[0].Log != "fake logs" ||
		logs[0].Spec.Container != "service" || logs[0].Spec.Run.Kind != "Restore" || logs[0].Spec.Run.UID != uid {
		t.Fatalf("kept target logs %+v", logs)
	}
	if _, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{}); err == nil {
		t.Fatal("the target must still be removed")
	}
}

// A Pod that is gone, or a container that never ran (the kubelet answers BadRequest while it waits to start), has no
// log to keep; that never holds up the run's end.
func TestAContainerThatNeverRanLeavesNoLogToKeep(t *testing.T) {
	gone := apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, "p")
	waiting := apierrors.NewBadRequest(`container "service" in pod "p" is waiting to start: trying and failing to pull image`)
	if !noLog(gone) || !noLog(waiting) || noLog(apierrors.NewServiceUnavailable("down")) || noLog(nil) {
		t.Fatal("which answers leave no log")
	}
}

// An attempt's log is copied once: a later pass neither reads its Pod's log again nor creates its StepLog again, and
// an AlreadyExists answer (another coordinator's, or one before a restart) means it is kept.
func TestALogIsCopiedOnce(t *testing.T) {
	e := newEnv(t)
	backup, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	e.kube.PrependReactor("get", "pods", func(a kt.Action) (bool, kruntime.Object, error) {
		if a.GetSubresource() == "log" {
			reads++
		}
		return false, nil, nil
	})
	r := e.runner()
	attempts := []api.Attempt{{Pod: "p", Node: "node-a", ExitCode: ptr(int32(1))}, {Pod: "q"}}
	for range 3 {
		if err := r.keepLogs(t.Context(), backup, "capture-1", "step", attempts, false); err != nil {
			t.Fatal(err)
		}
	}
	if reads != 1 || len(stepLogs(t, e)) != 1 {
		t.Fatalf("an ended attempt is read once and a running one not at all: %d reads, %d step logs", reads, len(stepLogs(t, e)))
	}
	exists := apierrors.NewAlreadyExists(archive.StepLogs.GroupResource(), "x")
	e.platform.PrependReactor("create", archive.StepLogResource, func(kt.Action) (bool, kruntime.Object, error) { return true, nil, exists })
	r = e.runner() // as after a restart
	for range 2 {
		if err := r.keepLogs(t.Context(), backup, "capture-1", "step", attempts, false); err != nil {
			t.Fatalf("a kept log is no failure: %v", err)
		}
	}
	if reads != 2 || len(stepLogs(t, e)) != 2 {
		t.Fatalf("an AlreadyExists answer means kept: %d reads, %d creates", reads, len(stepLogs(t, e)))
	}
}

// Keeping a log never holds up a run's end: the final copy skips what it cannot keep, and while a step runs only an
// answer that may change on the next pass waits for it.
func TestALogThatCannotBeKeptHoldsUpNoRun(t *testing.T) {
	e := newEnv(t)
	backup, err := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	refusal := apierrors.NewForbidden(archive.StepLogs.GroupResource(), "x", errors.New("no"))
	e.platform.PrependReactor("create", archive.StepLogResource, func(kt.Action) (bool, kruntime.Object, error) { return true, nil, refusal })
	attempts := []api.Attempt{{Pod: "p", ExitCode: ptr(int32(1))}}
	for _, all := range []bool{true, false} {
		if err := e.runner().keepLogs(t.Context(), backup, "capture-1", "step", attempts, all); err != nil {
			t.Fatalf("all=%v: a refused copy is skipped: %v", all, err)
		}
	}
	unavailable := apierrors.NewServiceUnavailable("yoink-api restarts")
	e.platform.PrependReactor("create", archive.StepLogResource, func(kt.Action) (bool, kruntime.Object, error) { return true, nil, unavailable })
	r := e.runner()
	if err := r.keepLogs(t.Context(), backup, "capture-1", "step", attempts, false); err == nil {
		t.Fatal("a running step's copy waits for an answer that may change")
	}
	if err := r.keepLogs(t.Context(), backup, "capture-1", "step", attempts, true); err != nil {
		t.Fatalf("the final copy never waits: %v", err)
	}
}

// A stopped Backup keeps the log of the step it stops before its Pods go.
func TestAStoppedBackupKeepsTheLogOfItsRunningStep(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), e.status().Steps[0].Job, metav1.GetOptions{})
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
	b, _ := e.platform.Resource(Backups).Namespace("shop").Get(t.Context(), e.backup, metav1.GetOptions{})
	_ = unstructured.SetNestedMap(b.Object, map[string]any{"requestedBy": "anna"}, "spec", "stop")
	if _, err := e.platform.Resource(Backups).Namespace("shop").Update(t.Context(), b, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseStopped {
		t.Fatalf("phase %s", s.Phase)
	}
	if logs := stepLogs(t, e); len(logs) != 1 || logs[0].Spec.Pod != pod.Name {
		t.Fatalf("kept logs %+v", logs)
	}
}

// A stopped Restore keeps the log of the step it stops before it removes the step's Job, whose Pods go with it.
func TestAStoppedRestoreKeepsTheLogOfItsRunningStepBeforeItsJobGoes(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := restore.GetNamespace()
	stored := mustGet(t, e, restore)
	uid := string(stored.GetUID())
	job := shortName(uid, "r1")
	if _, err := e.kube.BatchV1().Jobs(ns).Create(t.Context(), &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// the garbage collector takes the Job's Pods: once the Job is deleted, its Pod's log is gone
	jobGone := false
	e.kube.PrependReactor("delete", "jobs", func(a kt.Action) (bool, kruntime.Object, error) {
		jobGone = jobGone || a.(kt.DeleteAction).GetName() == job
		return false, nil, nil
	})
	e.kube.PrependReactor("get", "pods", func(a kt.Action) (bool, kruntime.Object, error) {
		if a.GetSubresource() == "log" && jobGone {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, job+"-x1")
		}
		return false, nil, nil
	})
	started := e.now.UTC().Format(time.RFC3339)
	stored.Object["status"] = map[string]any{"phase": api.Running, "steps": []any{
		map[string]any{"name": "fetch", "state": api.Succeeded, "started": started, "finished": started},
		map[string]any{"name": "target", "state": api.Succeeded, "started": started, "finished": started},
		map[string]any{"name": "restore-1", "state": api.Running, "started": started, "attempts": []any{map[string]any{"pod": job + "-x1", "node": "node-a"}}},
	}}
	_ = unstructured.SetNestedField(stored.Object, map[string]any{"requestedBy": "oidc:jdoe"}, "spec", "stop")
	stored, err := e.platform.Resource(Restores).Namespace(ns).Update(t.Context(), stored, metav1.UpdateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := e.runner()
	r.Catalogs = cat
	if err := r.ReconcileRestore(t.Context(), stored); err != nil {
		t.Fatal(err)
	}
	if got := readRestoreStatus(t, e, restore); got.Phase != api.RunStopped || !jobGone {
		t.Fatalf("phase %s, job removed %v", got.Phase, jobGone)
	}
	logs := stepLogs(t, e)
	if len(logs) != 1 || logs[0].Name != archive.Name(uid, "restore-1", job+"-x1") || logs[0].Log != "fake logs" {
		t.Fatalf("kept logs %+v", logs)
	}
}
