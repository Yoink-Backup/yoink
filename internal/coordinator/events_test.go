package coordinator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// drained are the Events recorded so far.
func drained(e *env) []string {
	var out []string
	for {
		select {
		case ev := <-e.events.Events:
			out = append(out, ev)
		default:
			return out
		}
	}
}

// expectEvents checks that each wanted Event, given as its type, reason, a part of its message and the kind of its
// object, was recorded, in this order.
func expectEvents(t *testing.T, got []string, want ...[4]string) {
	t.Helper()
	i := 0
	for _, ev := range got {
		if i < len(want) && strings.HasPrefix(ev, want[i][0]+" "+want[i][1]+" ") && strings.Contains(ev, want[i][2]) &&
			strings.Contains(ev, "involvedObject{kind="+want[i][3]+",") {
			i++
		}
	}
	if i < len(want) {
		t.Fatalf("missing %v after %d matches in\n%s", want[i], i, strings.Join(got, "\n"))
	}
}

// A capture run reports each step's start and end and its own start and outcome as Events on the Backup, and its start
// and outcome on its DataSet, so both explain themselves in kubectl describe and the console.
func TestACaptureRunReportsItsStepsAndOutcomeAsEvents(t *testing.T) {
	e := newEnv(t)
	endCapture(t, e, core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}, nil, true)
	got := drained(e)
	expectEvents(t, got,
		[4]string{"Normal", "BackupStarted", "orders-1", "Backup"},
		[4]string{"Normal", "BackupStarted", "orders-1", "DataSet"},
		[4]string{"Normal", "CaptureStarted", "capture step 1", "Backup"},
		[4]string{"Warning", "CaptureFailed", "OutOfMemory", "Backup"},
		[4]string{"Warning", "BackupFailed", "OutOfMemory", "Backup"},
		[4]string{"Warning", "BackupFailed", "OutOfMemory", "DataSet"},
	)
	for range 2 {
		_ = e.reconcile()
	}
	if again := drained(e); len(again) != 0 {
		t.Fatalf("a finished run reports nothing again: %v", again)
	}
}

// A Restore of mode `drill` reports its steps and its outcome as Events on the Restore, and its start and outcome as a
// restore test's on its DataSet, which it names by the UID its authorization holds.
func TestADrillReportsItsStepsAndOutcomeAsEvents(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	ns := "shop"
	reconcile := func() {
		t.Helper()
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	fullQuota(e)
	refuseTargetPods(e)
	reconcile()
	fetch := shortName(string(restore.GetUID()), "fetch")
	j, _ := e.kube.BatchV1().Jobs(ns).Get(t.Context(), fetch, metav1.GetOptions{})
	raw, _ := json.Marshal(api.StepReport{Result: json.RawMessage(`{"point":"` + point + `","run":"20261127t120000z","files":1}`)})
	pod := stepPod(fetch+"-x1", func(p *core.Pod) {
		p.Namespace, p.Labels, p.Status.InitContainerStatuses = ns, podLabels(j), nil
		p.Status.ContainerStatuses = []core.ContainerStatus{{Name: "fetch", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Reason: "Completed", Message: string(raw)}}}}
	})
	if err := e.kube.Tracker().Add(&pod); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	_, _ = e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{})
	reconcile()
	got := drained(e)
	expectEvents(t, got,
		[4]string{"Normal", "RestoreTestStarted", "orders-drill", "Restore"},
		[4]string{"Normal", "RestoreTestStarted", "orders-drill", "DataSet"},
		[4]string{"Normal", "FetchStarted", "fetch started", "Restore"},
		// the target starts beside the fetch, so its refusal stops the fetch
		[4]string{"Warning", "TargetFailed", "QuotaExceeded", "Restore"},
		[4]string{"Warning", "FetchFailed", "the restore failed", "Restore"},
		[4]string{"Warning", "RestoreTestFailed", "QuotaExceeded", "Restore"},
		[4]string{"Warning", "RestoreTestFailed", "QuotaExceeded", "DataSet"},
	)
	for _, ev := range got {
		if strings.Contains(ev, "kind=DataSet") && !strings.Contains(ev, "orders") {
			t.Fatalf("a DataSet's Event names another object: %s", ev)
		}
	}
}
