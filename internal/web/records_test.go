package web

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestTheHealthOfAProcedureBoundDataSet(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	at := func(hours float64) *metav1.Time {
		t := metav1.NewTime(now.Add(-time.Duration(hours * float64(time.Hour))))
		return &t
	}
	bound := statusview.DataSet{Binding: &statusview.ProcedureBinding{State: "Registered"}, Tier: "t2", Created: *at(100)}
	sealed := &statusview.Run{Phase: api.RunSucceeded, Started: at(1.1), Finished: at(1)}
	failed := &statusview.Run{Phase: api.RunFailed, Started: at(0.5)}
	verified := &statusview.Restore{Schedule: &api.RunSchedule{Tier: "t2"}, Phase: api.Succeeded, Outcome: statusview.Condition{Status: metav1.ConditionTrue, Reason: "Verified"}}
	refused := &statusview.Restore{Schedule: &api.RunSchedule{Tier: "t2"}, Phase: api.Failed, Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "VerifyFailed"}}
	inProgress := &statusview.Restore{Schedule: &api.RunSchedule{Tier: "t2"}, Phase: api.RestoreRestoring, Outcome: statusview.Condition{Status: metav1.ConditionUnknown}}
	for _, tc := range []struct {
		name string
		e    procedureEvidence
		want string
	}{
		{"a sealed point and a verified restore test", procedureEvidence{Backup: sealed, Sealed: sealed, Drill: verified, Cadence: time.Hour}, ""},
		{"the newest backup failed", procedureEvidence{Backup: failed, Sealed: sealed, Cadence: time.Hour}, "failed"},
		{"a failed restore test", procedureEvidence{Backup: sealed, Sealed: sealed, Drill: refused, Cadence: time.Hour}, "failed"},
		{"a restore test in progress", procedureEvidence{Backup: sealed, Sealed: sealed, Drill: inProgress, Cadence: time.Hour}, "running"},
		{"no point within the tier's cadence and a half", procedureEvidence{Backup: sealed, Sealed: sealed, Cadence: 30 * time.Minute}, "overdue"},
		{"no cadence readable", procedureEvidence{Backup: sealed, Sealed: sealed}, ""},
		{"no results yet", procedureEvidence{Cadence: 1000 * time.Hour}, "none"},
		{"never backed up since its creation", procedureEvidence{Cadence: time.Hour}, "none overdue"},
		{"backups unreadable", procedureEvidence{Unreadable: true, Cadence: time.Hour}, ""},
	} {
		if got := assessHealth(bound, tc.e, now).Keys(); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestProblemsComeFirst(t *testing.T) {
	records := dataSetRecords{
		{DataSet: statusview.DataSet{Namespace: "a", Name: "ok"}},
		{DataSet: statusview.DataSet{Namespace: "b", Name: "running"}, Health: dataSetHealth{Running: true}},
		{DataSet: statusview.DataSet{Namespace: "d", Name: "failed"}, Health: dataSetHealth{Failed: true, Running: true}},
		{DataSet: statusview.DataSet{Namespace: "e", Name: "overdue"}, Health: dataSetHealth{Overdue: true}},
		{DataSet: statusview.DataSet{Namespace: "f", Name: "none"}, Health: dataSetHealth{NoResults: true}},
	}
	sortRecords(records)
	var order []string
	for _, r := range records {
		order = append(order, r.Name)
	}
	if got := fmt.Sprint(order); got != "[failed overdue running none ok]" {
		t.Errorf("order %s", got)
	}
	if c := tiles(records, "datasets", 5, "/runs?outcome=running"); c != (healthCounts{Failed: 1, Overdue: 1, Running: 2, Total: 5, Controls: "datasets"}) {
		t.Errorf("counts %+v", c)
	}
	// the overview's running tile counts the runs that run and opens them
	if c := tiles(records, "overview", 5, "/runs?outcome=running"); c.Controls != "attention" || c.Running != 5 || c.RunningHref != "/runs?outcome=running" {
		t.Errorf("the overview's tiles: %+v", c)
	}
	var problems []string
	for _, r := range records.NeedAttention() {
		problems = append(problems, r.Name)
	}
	if got := fmt.Sprint(problems); got != "[failed overdue]" {
		t.Errorf("the attention list holds %s", got)
	}
}

func TestOnlyFailedRestoresNeedAttention(t *testing.T) {
	restores := []linkedRestore{
		{Restore: statusview.Restore{Name: "failed", Phase: api.Failed}},
		{Restore: statusview.Restore{Name: "verified", Phase: api.RestoreVerified}},
		{Restore: statusview.Restore{Name: "succeeded", Phase: api.Succeeded}},
		{Restore: statusview.Restore{Name: "new"}},
		{Restore: statusview.Restore{Name: "restoring", Phase: api.RestoreRestoring}},
	}
	var got []string
	for _, r := range needAttention(restores) {
		got = append(got, r.Name)
	}
	if fmt.Sprint(got) != "[failed]" {
		t.Errorf("got %v", got)
	}
}

func TestStepProgress(t *testing.T) {
	steps := []statusview.Step{{State: api.Succeeded}, {State: api.Running}, {State: "Pending"}}
	if got := stepProgress(steps); got != "1 of 3" {
		t.Errorf("got %q", got)
	}
	if stepProgress(nil) != "" {
		t.Error("a restore without steps reports progress")
	}
}

func TestAttentionKeepsOnlyOutstandingRestoreFailures(t *testing.T) {
	run := func(name, phase string) linkedRestore {
		return linkedRestore{Cluster: "east", Restore: statusview.Restore{Namespace: "db", DataSet: "orders", SourceUID: "a", Name: name, Mode: api.ModeDrill, Phase: phase}}
	}
	ok := run("retry", api.Succeeded)
	old := run("old", api.Failed)
	pending := run("pending", api.Running)
	other := old
	other.Cluster = "west"
	replaced := old
	replaced.SourceUID = "b"
	target := old
	target.Mode = api.ModeBeside
	targetOK := target
	targetOK.Phase = api.Succeeded
	targetOK.Name = "other-copy"
	historic := old
	historic.ReplacementCheck = true
	historic.RequestedPoint = "point-a"
	otherPoint := historic
	otherPoint.Phase = api.Succeeded
	otherPoint.RequestedPoint = "point-b"
	olderOK := ok
	olderOK.OlderPoint, olderOK.RequestedPoint = true, "point-a"
	olderFailed := old
	olderFailed.OlderPoint, olderFailed.RequestedPoint = true, "point-a"
	checked := old
	checked.ChangeTest = &api.ChangeTest{Digest: "old"}
	checkOK := ok
	checkOK.ChangeTest = &api.ChangeTest{Digest: "new"}
	scheduled := old
	scheduled.Schedule = &api.RunSchedule{Tier: "daily", Rule: 1, Select: "oldest"}
	newRule := ok
	newRule.Schedule = &api.RunSchedule{Tier: "daily", Rule: 2, Select: "latest"}
	atSite := old
	atSite.Schedule = &api.RunSchedule{Tier: "daily", Rule: 1, Select: "oldest", Site: "site-b"}
	noSite := ok
	noSite.Schedule = &api.RunSchedule{Tier: "daily", Rule: 1, Select: "oldest"}
	for _, tc := range []struct {
		name string
		runs []linkedRestore
		want int
	}{
		{"successful retry", []linkedRestore{ok, old}, 0}, {"repeat failures", []linkedRestore{old, old}, 1}, {"retry in progress", []linkedRestore{pending, old}, 1}, {"cluster", []linkedRestore{ok, other}, 1}, {"recreated dataset", []linkedRestore{ok, replaced}, 1}, {"different recovery request", []linkedRestore{targetOK, target}, 1}, {"historical point", []linkedRestore{otherPoint, ok, historic}, 1}, {"older point passed", []linkedRestore{olderOK, old}, 1}, {"older point retried", []linkedRestore{olderOK, ok, olderFailed}, 0}, {"older point failed", []linkedRestore{ok, olderFailed}, 1}, {"procedure changed", []linkedRestore{checkOK, checked}, 0}, {"schedule rule", []linkedRestore{newRule, ok, scheduled}, 1}, {"copy at another site", []linkedRestore{noSite, atSite}, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			before := fmt.Sprint(tc.runs)
			got := needAttention(tc.runs)
			if len(got) != tc.want || fmt.Sprint(tc.runs) != before {
				t.Fatalf("attention %v; source %v", got, tc.runs)
			}
		})
	}
}

func TestAttentionShowsTheFailedScheduledTestOnlyOnce(t *testing.T) {
	scheduled := statusview.Restore{Namespace: "db", Name: "nightly", DataSet: "orders", Phase: api.Failed, Mode: api.ModeDrill, Schedule: &api.RunSchedule{Rule: 1}}
	scheduled.Outcome.Status = metav1.ConditionFalse
	manual := scheduled
	manual.Name = "point-check"
	manual.Schedule = nil
	set := dataSetRecord{DataSet: statusview.DataSet{Binding: &statusview.ProcedureBinding{State: "Registered"}}, Cluster: "east", Health: dataSetHealth{Failed: true}, Procedure: procedureEvidence{Drill: &scheduled}}
	got := currentAttention(dataSetRecords{set}, []linkedRestore{{Cluster: "east", Restore: scheduled}, {Cluster: "east", Restore: manual}, {Cluster: "west", Restore: scheduled}})
	if len(got.Sets) != 1 || len(got.Restores) != 2 || got.Restores[0].Name != "point-check" || got.Restores[1].Cluster != "west" {
		t.Fatalf("attention: %+v", got)
	}
}
