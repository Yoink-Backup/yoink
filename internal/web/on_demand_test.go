package web

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// recordOf is a registered data set of a tier that backs up every hour, whose newest complete backup is nine days old.
func recordOf(schedule api.ScheduleStatus, change func(*procedureEvidence)) dataSetRecord {
	now := time.Now()
	at := func(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(-d)); return &t }
	sealed := &statusview.Run{Name: "orders-old", Phase: api.RunSucceeded, Started: at(9*24*time.Hour + time.Minute), Finished: at(9 * 24 * time.Hour)}
	e := procedureEvidence{Backup: sealed, Sealed: sealed, Cadence: time.Hour}
	if change != nil {
		change(&e)
	}
	d := statusview.DataSet{Namespace: "shop", Name: "orders", Tier: "t2", Created: *at(20 * 24 * time.Hour),
		Binding: &statusview.ProcedureBinding{State: "Registered"}, Schedule: schedule}
	return dataSetRecord{DataSet: d, Procedure: e, Health: assessHealth(d, e, now)}
}

// TestADataSetWithoutAScheduleIsOnDemand: nothing is late and nothing is due where no schedule starts a run, and a
// failure still shows.
func TestADataSetWithoutAScheduleIsOnDemand(t *testing.T) {
	onDemand := api.ScheduleStatus{OnDemand: true}
	ago := metav1.NewTime(time.Now().Add(-time.Hour))
	for name, tc := range map[string]struct {
		schedule api.ScheduleStatus
		change   func(*procedureEvidence)
		label    string
		words    string
		keys     string
	}{
		"scheduled": {api.ScheduleStatus{}, nil, "Overdue", "9 days old. Tier T2 backs up every hour.", "late"},
		"on demand": {onDemand, nil, "On demand", "No schedule backs it up: a backup runs only on request. Its newest complete backup is 9 days old.", "off"},
		"on demand, never backed up": {onDemand, func(e *procedureEvidence) { e.Backup, e.Sealed = nil, nil },
			"No backup yet", "No schedule backs it up: a backup runs only on request.", "off"},
		"on demand, failed backup": {onDemand, func(e *procedureEvidence) {
			e.Backup = &statusview.Run{Name: "orders-new", Phase: api.RunFailed, Started: &ago}
		}, "Backup failed", "", "fail"},
		"on demand, failed restore test": {onDemand, func(e *procedureEvidence) {
			e.Drill = &statusview.Restore{Name: "orders-test", Phase: api.Failed, Outcome: statusview.Condition{Status: metav1.ConditionFalse}}
		}, "Restore test failed", "", "fail"},
	} {
		r := recordOf(tc.schedule, tc.change)
		state := r.State()
		if state.Label != tc.label || !strings.Contains(state.Sentence, tc.words) || r.Statuses() != tc.keys {
			t.Errorf("%s: %+v, status %q", name, state, r.Statuses())
		}
		if next := r.NextBackupAt(); (next == nil) != tc.schedule.OnDemand {
			t.Errorf("%s: next backup %v", name, next)
		}
	}
}

// TestThePageOfAnOnDemandDataSetNamesNoNextRun: neither its glance nor its summary counts a slot from the tier.
func TestThePageOfAnOnDemandDataSetNamesNoNextRun(t *testing.T) {
	tier := statusview.Tier{CaptureEvery: time.Hour, RestoreTests: []statusview.TierTest{{Every: 24 * time.Hour, Select: []string{api.SelectLatest}}}}
	v := dataSetPage{Record: recordOf(api.ScheduleStatus{OnDemand: true}, nil), Tier: &tier}
	if v.NextBackup() != nil || v.NextTest() != nil {
		t.Errorf("next backup %v, next restore test %v", v.NextBackup(), v.NextTest())
	}
	slot := metav1.NewTime(time.Now().Add(-9 * 24 * time.Hour))
	run := runPage{Set: &v.Record.DataSet, Cadence: time.Hour}
	run.Run.Trigger.Slot = &slot
	if next := run.NextSlot(); next != nil {
		t.Errorf("a run's page names the next slot %v", next)
	}
	for template, want := range map[string]string{
		"dataset-glance":  "None: on demand only",
		"dataset-summary": "None: no schedule tests it, a restore test runs only on request.",
	} {
		var out strings.Builder
		if err := pages(place{}).ExecuteTemplate(&out, template, v); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) || strings.Contains(out.String(), "Not known") || strings.Contains(out.String(), "cannot be read") {
			t.Errorf("%s: %s", template, out.String())
		}
	}
}
