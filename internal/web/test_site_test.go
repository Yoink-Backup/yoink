package web

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// The console names the site whose copy a restore test reads wherever it says which point the test is of.
func TestTheConsoleNamesTheSiteOfARestoreTest(t *testing.T) {
	tier, err := statusview.TierOf(&unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"captureEvery": "1h", "restoreTests": []any{map[string]any{"every": "7d", "select": []any{"latest"}, "siteRef": "site-b"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC))
	page := func(schedule api.ScheduleStatus) dataSetPage {
		v := dataSetPage{Record: recordOf(schedule, nil), Tier: &tier}
		v.Record.Finished = []statusview.FinishedRestore{{Restore: "orders-test-latest-site-b", Mode: api.ModeDrill, Phase: api.Succeeded, Finished: &at, Site: "site-b"}}
		return v
	}
	const words = "the newest point from its copy at site site-b"
	for name, tc := range map[string]struct {
		template string
		page     dataSetPage
		want     string
	}{
		"next, from the schedule": {"dataset-summary", page(api.ScheduleStatus{NextRestoreTest: &api.NextRun{At: at, Tier: "t2", Every: "7d", Rule: 1, Select: "latest", Site: "site-b"}}), "tests a restore of " + words},
		"next, from the tier":     {"dataset-summary", page(api.ScheduleStatus{}), "tests a restore of " + words},
		"unavailable":             {"dataset-summary", page(api.ScheduleStatus{UnavailableRestoreTests: []api.UnavailableTest{{Select: "latest", Site: "site-b", Rule: 1}}}), "The restore test of " + words},
		"finished":                {"dataset-finished", page(api.ScheduleStatus{}), "restore test from its copy at site site-b"},
	} {
		var out strings.Builder
		if err := pages(place{}).ExecuteTemplate(&out, tc.template, tc.page); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: no %q in %s", name, tc.want, out.String())
		}
	}
}

// A person's restore reads the capture site's copy: a test of another site's says nothing of it beside the point.
func TestAPointsTestResultIsOfTheCaptureSitesCopy(t *testing.T) {
	run := func(outcome, site string) runView {
		return runView{Run: statusview.Run{Kind: statusview.RunTest, RequestedPoint: "p", Outcome: outcome,
			Trigger: statusview.Trigger{Rule: &api.RunSchedule{Select: "latest", Site: site}}}}
	}
	got := tested([]runView{run(statusview.OutcomeFailed, "site-b"), run(statusview.OutcomeSucceeded, "")})
	if got["p"] != "restore test passed" {
		t.Fatalf("%v", got)
	}
}
