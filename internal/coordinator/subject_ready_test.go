package coordinator

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"
)

// firstSlot is the slot of the scheduled Backup the tests of the first slot run: 00:00 to 06:00 UTC.
var firstSlot = time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

// scheduled makes the env's Backup the scheduler's of firstSlot and puts its subject, ready or not, beside it.
func (e *env) scheduled(ready string) {
	e.t.Helper()
	b := e.get()
	b.Object["spec"] = map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule",
		"schedule": map[string]any{"slot": firstSlot.Format(time.RFC3339), "tier": "t1", "every": "6h"}}
	if _, err := e.platform.Resource(Backups).Namespace("shop").Update(e.t.Context(), b, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	e.now = firstSlot.Add(15 * time.Minute)
	subject := e.reg.subject.DeepCopy()
	if _, err := e.platform.Resource(databases).Namespace("shop").Create(e.t.Context(), subject, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	e.subjectReady(ready)
}

// subjectReady sets the subject's Ready condition, as its controller reports it.
func (e *env) subjectReady(status string) {
	e.t.Helper()
	subject, err := e.platform.Resource(databases).Namespace("shop").Get(e.t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{
		"type": "Ready", "status": status, "reason": "Reconciling", "message": "roles are not provisioned yet",
		"lastTransitionTime": e.now.Format(time.RFC3339),
	}}}
	if status == "True" {
		subject.Object["status"].(map[string]any)["conditions"].([]any)[0].(map[string]any)["reason"] = "Available"
	}
	if _, err := e.platform.Resource(databases).Namespace("shop").UpdateStatus(e.t.Context(), subject, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) dataSet() *unstructured.Unstructured {
	e.t.Helper()
	ds, err := e.platform.Resource(api.DataSets).Namespace("shop").Get(e.t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return ds
}

func (e *env) readySince() string {
	since, _, _ := unstructured.NestedString(e.dataSet().Object, "status", "subjectReadySince")
	return since
}

func (e *env) jobs() int {
	e.t.Helper()
	jobs, err := e.kube.BatchV1().Jobs("shop").List(e.t.Context(), metav1.ListOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	return len(jobs.Items)
}

func (e *env) sawEvent(want ...string) bool {
	for {
		select {
		case got := <-e.events.Events:
			if all(got, want) {
				return true
			}
		default:
			return false
		}
	}
}

func all(s string, parts []string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// The first scheduled backup of a subject that has never been Ready waits for it, visibly: the Backup's reason is
// SubjectNotReady and its message names the subject and the condition. It starts at the pass after the subject turns
// Ready, and the DataSet records that the subject has been Ready.
func TestTheFirstSlotWaitsForItsSubjectAndProceedsOnceItIsReady(t *testing.T) {
	e := newEnv(t)
	e.scheduled("False")
	for range 2 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if s.Phase != "" || s.Reason != string(failure.SubjectNotReady) || s.StartedAt != nil ||
		!all(s.Message, []string{"Database orders", "condition Ready is False", "Reconciling", "roles are not provisioned yet", "2026-12-03T06:00:00Z"}) {
		t.Fatalf("the first slot must wait for its subject and say why: %+v", s)
	}
	if e.jobs() != 0 || e.reg.frozen != 0 {
		t.Fatal("a waiting Backup must not freeze or run anything")
	}
	if !e.sawEvent("Normal BackupWaitsForSubject", "Database orders") {
		t.Fatal("the wait must be reported as an Event")
	}
	if e.readySince() != "" {
		t.Fatal("a subject that was never Ready must not be recorded as Ready")
	}
	e.now = e.now.Add(4 * time.Minute)
	e.subjectReady("True")
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Reason != "" || len(s.Steps) != 1 || s.Steps[0].State != StepReleased {
		t.Fatalf("the Backup must start once its subject is Ready: %+v", s)
	}
	if since := e.readySince(); since != e.now.Format(time.RFC3339) {
		t.Fatalf("the DataSet must record when its subject became Ready, got %q", since)
	}
}

// A first slot that passes without its subject turning Ready ends as SubjectNotReady, not Failed, and leaves no point:
// what the age of the data set's backups is read from stays as it was, so no alert on that age is masked.
func TestAFirstSlotWhoseSubjectNeverTurnsReadyEndsSubjectNotReady(t *testing.T) {
	e := newEnv(t)
	e.scheduled("False")
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	e.now = firstSlot.Add(6 * time.Hour)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseSubjectNotReady || s.Reason != string(failure.SubjectNotReady) || s.FinishedAt == nil || s.StartedAt != nil ||
		s.Point != nil || len(s.Steps) != 0 || !strings.Contains(s.Message, "Database orders") {
		t.Fatalf("the slot must end as SubjectNotReady: %+v", s)
	}
	if !terminal(s.Phase) {
		t.Fatal("SubjectNotReady is an end")
	}
	if !e.sawEvent("Warning BackupSubjectNotReady", "Database orders") {
		t.Fatal("the end must be reported as a Warning")
	}
	if e.jobs() != 0 || e.reg.frozen != 0 {
		t.Fatal("a Backup that ended SubjectNotReady must not have run anything")
	}
	runs, err := e.platform.Resource(Backups).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if api.NewestPoint(runs.Items, "shop", "orders") != "" {
		t.Fatal("a Backup that ended SubjectNotReady must not count as a point")
	}
	// a later pass changes nothing: the end is final
	e.now = e.now.Add(time.Hour)
	e.subjectReady("True")
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := e.status(); got.Phase != PhaseSubjectNotReady {
		t.Fatalf("an ended Backup must stay ended: %+v", got)
	}
}

// Once the subject has been Ready, a scheduled backup never waits for it: one of a subject that is not Ready now runs
// and fails as any backup does, because that is when a backup matters. A data set with a sealed point counts as one
// whose subject has been Ready.
func TestABackupOfASubjectThatWasReadyBeforeDoesNotWait(t *testing.T) {
	for name, before := range map[string]func(*env){
		"recorded": func(e *env) {
			ds := e.dataSet()
			ds.Object["status"].(map[string]any)["subjectReadySince"] = "2026-12-01T10:00:00Z"
			if _, err := e.platform.Resource(api.DataSets).Namespace("shop").UpdateStatus(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
		"sealed point": func(e *env) {
			done := object(g, "Backup", "shop", "orders-0", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "request"})
			done.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": "sha256:" + strings.Repeat("a", 64), "run": "r1", "bytes": int64(1)}}
			if _, err := e.platform.Resource(Backups).Namespace("shop").Create(t.Context(), done, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.t = t
			e.scheduled("False")
			before(e)
			if err := e.reconcile(); err != nil {
				t.Fatal(err)
			}
			if s := e.status(); s.Phase != PhaseRunning || s.Reason == string(failure.SubjectNotReady) {
				t.Fatalf("a subject that has been Ready must not be waited for: %+v", s)
			}
		})
	}
}

// A person's backup never waits for the subject, and neither waits behind a first slot that does.
func TestARequestedBackupDoesNotWaitForTheSubject(t *testing.T) {
	e := newEnv(t)
	e.scheduled("False")
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	asked := object(g, "Backup", "shop", "orders-asked", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "request"})
	asked.SetCreationTimestamp(metav1.NewTime(e.now.Add(time.Minute)))
	if _, err := e.platform.Resource(Backups).Namespace("shop").Create(t.Context(), asked, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.backup = "orders-asked"
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseRunning {
		t.Fatalf("a person's backup must run while the first slot waits for its subject: %+v", s)
	}
}

// What says that the subject has been Ready lives in the DataSet's status, never in a coordinator's memory: the
// scheduler records it at the pass that sees the subject Ready, and a restarted coordinator's first slot then does not
// wait for a subject that is not Ready again.
func TestTheRecordThatTheSubjectWasReadySurvivesARestart(t *testing.T) {
	e := newEnv(t)
	e.scheduled("True")
	scheduler := func() *Scheduler {
		return &Scheduler{Platform: coordinatorAPI.Dynamic(e.platform), Now: func() time.Time { return e.now }, Subjects: e.reg.StoreResource}
	}
	if err := scheduler().Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	since := e.readySince()
	if since != e.now.Format(time.RFC3339) {
		t.Fatalf("the scheduler must record the subject's readiness, got %q", since)
	}
	// the coordinator restarts; meanwhile the subject is not Ready any more
	e.now = e.now.Add(time.Minute)
	e.subjectReady("False")
	if err := scheduler().Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := e.readySince(); got != since {
		t.Fatalf("the record must stay as it was, got %q", got)
	}
	if err := e.reconcile(); err != nil { // reconcile builds a new Runner
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseRunning || s.Reason == string(failure.SubjectNotReady) {
		t.Fatalf("after a restart a subject that has been Ready must not be waited for: %+v", s)
	}
}

// The scheduler serves yoink_backup_subject_not_ready for a data set whose first slot waits for its subject (state
// Waiting) or passed without it (state Ended), and lets the next slot try again under the same rule.
func TestTheSchedulerServesTheFirstSlotsWaitAndTriesTheNextSlot(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h"})
	ds := registered("orders", "t1", "Registered")
	ds.Object["spec"].(map[string]any)["subjectRef"] = map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "orders"}
	subject := object("platform.example/v1", "Database", "shop", "orders", map[string]any{})
	subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Reconciling"}}}
	waiting := object(g, "Backup", "shop", "orders-20261203t0000z", map[string]any{"dataSetRef": map[string]any{"name": "orders"}, "trigger": "schedule",
		"schedule": map[string]any{"slot": firstSlot.Format(time.RFC3339), "tier": "t1", "every": "6h"}})
	waiting.Object["status"] = map[string]any{"reason": string(failure.SubjectNotReady), "message": "waits"}
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, tier, ds, subject, waiting)
	now := firstSlot.Add(time.Hour)
	gauge := (&metrics.Registry{}).New("yoink_backup_subject_not_ready", "gauge", "")
	reg := &registrations{}
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, SubjectNotReady: gauge, Subjects: reg.StoreResource,
		Events: record.NewFakeRecorder(16)}
	labels := func(state string) map[string]string {
		return map[string]string{"namespace": "shop", "data_set": "orders", "state": state}
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v, ok := gauge.Value(labels("Waiting")); !ok || v != 1 {
		t.Fatalf("a waiting first slot must be served, got %v %v", v, ok)
	}
	// the slot passes: the runner ends the Backup as SubjectNotReady, and the next slot gets its own Backup
	waiting.Object["status"] = map[string]any{"phase": PhaseSubjectNotReady, "reason": string(failure.SubjectNotReady), "message": "ended",
		"finishedAt": firstSlot.Add(6 * time.Hour).Format(time.RFC3339)}
	if _, err := platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), waiting, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	now = firstSlot.Add(6*time.Hour + time.Minute)
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if v, ok := gauge.Value(labels("Ended")); !ok || v != 1 {
		t.Fatalf("a first slot that ended SubjectNotReady must be served, got %v %v", v, ok)
	}
	if _, ok := gauge.Value(labels("Waiting")); ok {
		t.Fatal("an ended first slot no longer waits")
	}
	if _, err := platform.Resource(Backups).Namespace("shop").Get(t.Context(), "orders-20261203t0600z", metav1.GetOptions{}); err != nil {
		t.Fatalf("the next slot must try again: %v", err)
	}
	// once the subject is Ready, the record is written and the gauge clears
	subject.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": now.Format(time.RFC3339)}}}
	if _, err := platform.Resource(databases).Namespace("shop").UpdateStatus(t.Context(), subject, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, ok := gauge.Value(labels("Ended")); ok {
		t.Fatal("a data set whose subject has been Ready waits no more")
	}
	live, err := platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if since, _, _ := unstructured.NestedString(live.Object, "status", "subjectReadySince"); since != now.Format(time.RFC3339) {
		t.Fatalf("the scheduler must record the subject's readiness, got %q", since)
	}
}

// What counts as Ready is what Kubernetes reports of the subject itself: its Ready condition, and a status its
// controller has caught up with. A kind that reports no Ready condition has nothing to wait for.
func TestReadinessIsTheSubjectsOwnReadyCondition(t *testing.T) {
	now := firstSlot
	for name, c := range map[string]struct {
		status map[string]any
		gen    int64
		ready  bool
		why    string
	}{
		"ready":            {map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}, 1, true, ""},
		"not ready":        {map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Creating", "message": "waiting for roles"}}}, 1, false, "condition Ready is False (Creating: waiting for roles)"},
		"unknown":          {map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "Unknown"}}}, 1, false, "condition Ready is Unknown"},
		"no condition":     {map[string]any{"conditions": []any{map[string]any{"type": "Synced", "status": "True"}}}, 1, true, ""},
		"no status":        {nil, 1, true, ""},
		"behind":           {map[string]any{"observedGeneration": int64(1), "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}, 2, false, "status.observedGeneration 1 is behind generation 2"},
		"condition behind": {map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)}}}, 2, false, "condition Ready describes generation 1, not 2"},
	} {
		t.Run(name, func(t *testing.T) {
			obj := object("platform.example/v1", "Database", "shop", "orders", map[string]any{})
			obj.SetGeneration(c.gen)
			if c.status != nil {
				obj.Object["status"] = c.status
			}
			got := readinessOf(obj, now)
			if got.Ready != c.ready || !strings.Contains(got.Why, c.why) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// A data set's subject is not always what tells that its data can be captured: a store may be Ready before the service
// that writes or serves its data is, or before a seed fills it. The DataSet names those objects in
// spec.readinessRefs, and the first slot waits for each of them as for its subject.
func TestTheFirstSlotWaitsForTheDataSetsReadinessRefs(t *testing.T) {
	e := newEnv(t)
	e.scheduled("True")
	ds := e.dataSet()
	ds.Object["spec"].(map[string]any)["readinessRefs"] = []any{map[string]any{"apiVersion": "platform.example/v1", "kind": "Database", "name": "api"}}
	if _, err := e.platform.Resource(api.DataSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	api := object("platform.example/v1", "Database", "shop", "api", map[string]any{})
	api.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "Seeding"}}}
	if _, err := e.platform.Resource(databases).Namespace("shop").Create(t.Context(), api, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != "" || s.Reason != string(failure.SubjectNotReady) || !strings.Contains(s.Message, "Database api is not Ready") {
		t.Fatalf("the first slot must wait for its readiness refs: %+v", s)
	}
	if e.readySince() != "" {
		t.Fatal("a data set whose readiness ref was never Ready must not be recorded as Ready")
	}
	api.Object["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": e.now.Format(time.RFC3339)}}}
	if _, err := e.platform.Resource(databases).Namespace("shop").UpdateStatus(t.Context(), api, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if s := e.status(); s.Phase != PhaseRunning {
		t.Fatalf("the Backup must start once its readiness refs are Ready: %+v", s)
	}
}

// Workloads report no Ready condition; generic tools read their rollout instead: every replica updated and available
// (a Deployment), updated and ready (a StatefulSet), scheduled, updated and ready (a DaemonSet), or a Job that
// completed. Until then the first slot waits for them as for any subject.
func TestAWorkloadIsReadyOnceItsRolloutIs(t *testing.T) {
	for name, c := range map[string]struct {
		apiVersion, kind string
		spec, status     map[string]any
		ready            bool
		why              string
	}{
		"deployment rolled out": {"apps/v1", "Deployment", map[string]any{"replicas": int64(2)},
			map[string]any{"observedGeneration": int64(1), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(2)}, true, ""},
		"deployment starting": {"apps/v1", "Deployment", map[string]any{"replicas": int64(2)},
			map[string]any{"observedGeneration": int64(1), "replicas": int64(2), "updatedReplicas": int64(2), "availableReplicas": int64(1)}, false, "1 of 2 replicas available"},
		"deployment of one by default": {"apps/v1", "Deployment", map[string]any{},
			map[string]any{"observedGeneration": int64(1)}, false, "0 of 1 replicas updated"},
		"deployment rolling": {"apps/v1", "Deployment", map[string]any{"replicas": int64(1)},
			map[string]any{"observedGeneration": int64(1), "replicas": int64(2), "updatedReplicas": int64(1), "availableReplicas": int64(1)}, false, "old replicas"},
		"statefulset ready": {"apps/v1", "StatefulSet", map[string]any{"replicas": int64(1)},
			map[string]any{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1), "currentRevision": "r1", "updateRevision": "r1"}, true, ""},
		"statefulset not ready": {"apps/v1", "StatefulSet", map[string]any{"replicas": int64(1)},
			map[string]any{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(0)}, false, "0 of 1 replicas ready"},
		"daemonset ready": {"apps/v1", "DaemonSet", map[string]any{},
			map[string]any{"observedGeneration": int64(1), "desiredNumberScheduled": int64(3), "updatedNumberScheduled": int64(3), "numberReady": int64(3)}, true, ""},
		"job complete": {"batch/v1", "Job", map[string]any{},
			map[string]any{"conditions": []any{map[string]any{"type": "Complete", "status": "True"}}}, true, ""},
		"job running": {"batch/v1", "Job", map[string]any{}, map[string]any{"active": int64(1)}, false, "has not completed"},
	} {
		t.Run(name, func(t *testing.T) {
			obj := object(c.apiVersion, c.kind, "shop", "w", c.spec)
			obj.SetGeneration(1)
			obj.Object["status"] = c.status
			got := readinessOf(obj, firstSlot)
			if got.Ready != c.ready || !strings.Contains(got.Why, c.why) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// failFirstStep ends the env's Backup's first step with a result of another step, which fails the run.
func (e *env) failFirstStep() {
	e.t.Helper()
	s := e.status()
	job, err := e.kube.BatchV1().Jobs("shop").Get(e.t.Context(), s.Steps[0].Job, metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"result": map[string]any{"stepDigest": "sha256:" + strings.Repeat("0", 64)}})
	if _, err := e.kube.CoreV1().Pods("shop").Create(e.t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "p", Labels: podLabels(job)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "capture-1", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
	}, metav1.CreateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(e.t.Context(), job, metav1.UpdateOptions{}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.reconcile(); err != nil {
		e.t.Fatal(err)
	}
}

// A run that fails records whether its subject and its readiness refs were Ready when it failed: why one was not in
// status.notReadyAtFailure, nothing while all were. A change test retries a capture that failed while they were not.
func TestAFailedRunRecordsWhetherItsSubjectWasReady(t *testing.T) {
	for ready, want := range map[string]string{"False": "Database orders is not Ready: condition Ready is False", "True": ""} {
		t.Run("Ready "+ready, func(t *testing.T) {
			e := newEnv(t)
			e.t = t
			subject := e.reg.subject.DeepCopy()
			if _, err := e.platform.Resource(databases).Namespace("shop").Create(t.Context(), subject, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			e.subjectReady("True")
			for range 3 {
				if err := e.reconcile(); err != nil {
					t.Fatal(err)
				}
			}
			e.subjectReady(ready)
			e.failFirstStep()
			s := e.status()
			if s.Phase != PhaseFailed || !strings.HasPrefix(s.NotReadyAtFailure, want) || (want == "") != (s.NotReadyAtFailure == "") {
				t.Fatalf("notReadyAtFailure %q, want %q: %+v", s.NotReadyAtFailure, want, s)
			}
		})
	}
}
