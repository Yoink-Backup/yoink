package statusview_test

import (
	"encoding/json"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func object(t *testing.T, raw string) *unstructured.Unstructured {
	t.Helper()
	o := &unstructured.Unstructured{}
	if err := json.Unmarshal([]byte(raw), &o.Object); err != nil {
		t.Fatal(err)
	}
	return o
}

func TestABackupIsARunWithItsSlotStepsAndPoint(t *testing.T) {
	r, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-1100","namespace":"shop","uid":"b1"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"schedule","schedule":{"slot":"2026-11-27T11:00:00Z","tier":"t1","every":"1h"}},
		"status":{"phase":"Failed","message":"capture step 2 failed: exit status 1","catalog":"sha256:c",
			"steps":[{"index":1,"phase":"capture","state":"Succeeded","job":"j1","attempt":1},{"index":2,"phase":"capture","state":"Failed","job":"j2-a2","attempt":2,"message":"exit status 1"}]}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != statusview.RunBackup || r.Outcome != statusview.OutcomeFailed || r.Trigger.By != "schedule" || r.Trigger.Slot == nil ||
		r.Message != "capture step 2 failed: exit status 1" || r.Catalog != "sha256:c" || r.DataSet != "orders" {
		t.Fatalf("run: %+v", r)
	}
	failed := r.FailedStep()
	if failed == nil || failed.Number != 2 || failed.Phase != "Capture" || failed.Key != "capture-2" || failed.Attempt != 2 || r.Running() != nil {
		t.Fatalf("failed step: %+v", failed)
	}
}

func TestARestoreIsATestWhenItIsADrillAndNamesWhoAskedForIt(t *testing.T) {
	r, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"check","namespace":"shop","uid":"r1","creationTimestamp":"2026-11-27T10:00:00Z"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill",
			"authorization":{"cluster":"inner","dataSetUID":"d","dataSetGeneration":1,"subjectUID":"s","requestedBy":"oidc:jonas","requesterUID":"u"}},
		"status":{"phase":"Restoring","steps":[{"name":"fetch","state":"Succeeded","started":"2026-11-27T10:00:05Z","finished":"2026-11-27T10:00:10Z"},{"name":"restore-1","state":"Running","started":"2026-11-27T10:00:11Z"}]}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != statusview.RunTest || r.Engine != statusview.EngineProcedure || r.Outcome != statusview.OutcomeRunning ||
		r.Trigger.By != "person" || r.Trigger.Person != "oidc:jonas" || r.RequestedPoint != "sha256:p" || r.Started == nil {
		t.Fatalf("run: %+v", r)
	}
	if step := r.Running(); step == nil || step.Number != 2 || step.Phase != "Restore" || step.Index != 1 || r.Steps[0].Label != "Fetch and check the point" {
		t.Fatalf("steps: %+v", r.Steps)
	}
}

func TestOnlyTheRecordedTierRuleMakesARestoreTestScheduled(t *testing.T) {
	// a label is anyone's to set; the tier rule in the spec is only the scheduler's (the restore reviewer)
	r, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"t","namespace":"shop","labels":{"yoink-backup.org/scheduled":"restore-test"},"annotations":{"yoink-backup.org/scheduled-for":"2026-11-27T10:00:00Z"}},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill",
			"authorization":{"cluster":"inner","dataSetUID":"d","dataSetGeneration":1,"subjectUID":"s","requestedBy":"oidc:jonas"}},
		"status":{"phase":"Running"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if r.Trigger.By != "person" || r.Trigger.Person != "oidc:jonas" || r.Trigger.Slot != nil {
		t.Fatalf("a labelled restore test without a recorded tier rule is the person's: %+v", r.Trigger)
	}
}

func TestARunSaysWhoStartedItWhyAndWhichTierRule(t *testing.T) {
	requested, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-now","namespace":"shop","uid":"b2"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"request","requestedBy":"oidc:jonas","reason":"before the schema change"},
		"status":{"phase":"Running"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if requested.Trigger.By != "person" || requested.Trigger.Person != "oidc:jonas" || requested.Trigger.Reason != "before the schema change" || requested.Trigger.Rule != nil {
		t.Fatalf("a person's backup names them and their reason: %+v", requested.Trigger)
	}
	scheduled, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-1200","namespace":"shop","uid":"b3"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"schedule","schedule":{"slot":"2026-11-27T12:00:00Z","tier":"t1","every":"6h"}},
		"status":{"phase":"Running"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if scheduled.Trigger.By != "schedule" || scheduled.Trigger.Slot == nil || scheduled.Trigger.Rule == nil || scheduled.Trigger.Rule.Tier != "t1" || scheduled.Trigger.Rule.Every != "6h" {
		t.Fatalf("a scheduled backup names its tier's slot and cadence: %+v", scheduled.Trigger)
	}
	drill, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"orders-test-latest-20261127t0000z","namespace":"shop","uid":"r2"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill",
			"schedule":{"slot":"2026-11-27T00:00:00Z","tier":"t1","rule":2,"every":"24h","select":"latest"},
			"authorization":{"cluster":"inner","dataSetUID":"d","dataSetGeneration":1,"subjectUID":"s","requestedBy":"system:serviceaccount:backup:yoink-coordinator"}},
		"status":{"phase":"Running"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if drill.Trigger.By != "rule" || drill.Trigger.Slot == nil || drill.Trigger.Rule == nil || drill.Trigger.Rule.Rule != 2 || drill.Trigger.Rule.Select != "latest" {
		t.Fatalf("a scheduled restore test names its tier rule: %+v", drill.Trigger)
	}
	beside, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"b","namespace":"shop"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"beside","reason":"a customer's deleted rows",
			"authorization":{"cluster":"inner","requestedBy":"oidc:jonas"}},
		"status":{"phase":"Restoring"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if beside.Trigger.By != "person" || beside.Trigger.Person != "oidc:jonas" || beside.Trigger.Reason != "a customer's deleted rows" {
		t.Fatalf("a person's request names its requester and reason: %+v", beside.Trigger)
	}
}

func TestAStoppedRunSaysWhoStoppedItInPlainWords(t *testing.T) {
	backup, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-now","namespace":"shop","uid":"b4"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"request","requestedBy":"oidc:jonas","stop":{"requestedBy":"oidc:jdoe","reason":"wrong data set"}},
		"status":{"phase":"Stopped","reason":"Stopped","message":"Stopped by oidc:jdoe: wrong data set",
			"steps":[{"index":1,"phase":"capture","state":"Stopped","job":"j1","attempt":1,"message":"stopped by oidc:jdoe"}]}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if backup.Outcome != statusview.OutcomeStopped || backup.Stop == nil || backup.Stop.RequestedBy != "oidc:jdoe" || backup.Stop.Reason != "wrong data set" ||
		backup.Explanation == nil || backup.Message != "Stopped by oidc:jdoe: wrong data set" || backup.Running() != nil {
		t.Fatalf("a stopped backup: %+v", backup)
	}
	drill, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"check","namespace":"shop","uid":"r3"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill","stop":{"requestedBy":"oidc:jdoe"},
			"authorization":{"cluster":"inner","dataSetUID":"d","dataSetGeneration":1,"subjectUID":"s","requestedBy":"oidc:jonas"}},
		"status":{"phase":"Stopped","conditions":[{"type":"Succeeded","status":"False","reason":"Stopped","message":"Stopped by oidc:jdoe","lastTransitionTime":"2026-11-27T10:01:00Z"}]}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if drill.Outcome != statusview.OutcomeStopped || drill.Stop == nil || drill.Stop.RequestedBy != "oidc:jdoe" || drill.Explanation == nil {
		t.Fatalf("a stopped restore test: %+v", drill)
	}
}

func TestAStoppedRestoreHasEnded(t *testing.T) {
	r, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"check","namespace":"shop","uid":"r4"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill","stop":{"requestedBy":"oidc:jdoe"}},
		"status":{"phase":"Stopped","steps":[{"name":"fetch","state":"Stopped","started":"2026-11-27T10:00:00Z","finished":"2026-11-27T10:02:00Z"}],
			"conditions":[{"type":"Succeeded","status":"False","reason":"Stopped","message":"Stopped by oidc:jdoe","lastTransitionTime":"2026-11-27T10:02:00Z"}]}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if r.Finished == nil || !r.Finished.Time.Equal(time.Date(2026, 11, 27, 10, 2, 0, 0, time.UTC)) {
		t.Fatalf("a stopped restore ended when its last step did: %+v", r.Finished)
	}
}

// A change test, a capture or a restore test the coordinator started for a procedure's new content digest, says so with
// the digest, never as a person's run.
func TestAChangeTestSaysItTestsAProceduresDigest(t *testing.T) {
	const digest = "sha256:abababababababababababababababababababababababababababababababab"
	b, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-change-abababab","namespace":"shop","uid":"b1"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"change-test","changeTest":{"digest":"`+digest+`","stepImage":"r.example/yoink@sha256:00"}},
		"status":{"phase":"Running"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if b.Trigger.By != "change" || b.Trigger.Digest != digest {
		t.Fatalf("capture trigger: %+v", b.Trigger)
	}
	r, err := statusview.RestoreRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"orders-change-abababab","namespace":"shop","uid":"r1"},
		"spec":{"mode":"drill","dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"p"},"changeTest":{"digest":"`+digest+`","stepImage":"r.example/yoink@sha256:00"}}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if r.Trigger.By != "change" || r.Trigger.Digest != digest {
		t.Fatalf("restore test trigger: %+v", r.Trigger)
	}
}

// A first slot that passed while it waited for its subject is neither a success nor a failure, and says so in the
// catalog's plain words; while it waits it is a waiting run that names its subject.
func TestAFirstSlotThatWaitedForItsSubjectSaysSo(t *testing.T) {
	ended, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-20261203t0000z","namespace":"shop","uid":"b5"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"schedule","schedule":{"slot":"2026-12-03T00:00:00Z","tier":"t1","every":"6h"}},
		"status":{"phase":"SubjectNotReady","reason":"SubjectNotReady","message":"the first backup of data set orders did not run"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if ended.Outcome != statusview.OutcomeSubjectNotReady || ended.Explanation == nil || ended.Message == "" {
		t.Fatalf("an ended first slot: %+v", ended)
	}
	waiting, err := statusview.BackupRun(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Backup",
		"metadata":{"name":"orders-20261203t0000z","namespace":"shop","uid":"b6"},
		"spec":{"dataSetRef":{"name":"orders"},"trigger":"schedule","schedule":{"slot":"2026-12-03T00:00:00Z","tier":"t1","every":"6h"}},
		"status":{"reason":"SubjectNotReady","message":"the first backup of data set orders waits for its subject"}}`), "inner")
	if err != nil {
		t.Fatal(err)
	}
	if waiting.Outcome != statusview.OutcomeWaiting || waiting.Message != "the first backup of data set orders waits for its subject" {
		t.Fatalf("a waiting first slot: %+v", waiting)
	}
}

func TestARestoreTestOfAnOlderPointSaysSo(t *testing.T) {
	r, _, err := statusview.RestoreOf(object(t, `{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Restore",
		"metadata":{"name":"old","namespace":"shop"},
		"spec":{"dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"sha256:p"},"mode":"drill"},
		"status":{"phase":"Running","olderPoint":true}}`), "inner")
	if err != nil || !r.OlderPoint {
		t.Fatalf("%+v, %v", r, err)
	}
}
