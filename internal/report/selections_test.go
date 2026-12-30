package report

import (
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const day = 24 * time.Hour

// selecting is good with a tier that tests the newest point daily and the oldest and a random one weekly, each of them
// passed in time.
func selecting() Facts {
	f := good()
	tier := f.Declared.Tiers["gold"]
	tier.RestoreTests = []statusview.TierTest{{Every: day, Select: []string{"latest"}}, {Every: 7 * day, Select: []string{"oldest", "random"}}}
	f.Declared.Tiers["gold"] = tier
	f.DataSets[0].Schedule.RestoreTestCadences = []api.TestCadence{{Tier: "gold", Select: "latest", Every: "24h"},
		{Tier: "gold", Select: "oldest", Every: "168h"}, {Tier: "gold", Select: "random", Every: "168h"}}
	passed := func(name string, age time.Duration, selects ...string) statusview.FinishedRestore {
		return statusview.FinishedRestore{Restore: name, Mode: "drill", Phase: "Succeeded", Class: "Verified", Finished: ago(age), Selects: selects}
	}
	// the newest point's test has no selects, as a person's
	f.DataSets[0].Finished = []statusview.FinishedRestore{passed("orders-random", 3*day, "random"), passed("orders-oldest", 3*day, "oldest"), passed("orders-latest", time.Hour)}
	return f
}

// without drops the finished test of that name.
func without(f *Facts, name string) {
	f.DataSets[0].Finished = slices.DeleteFunc(f.DataSets[0].Finished, func(r statusview.FinishedRestore) bool { return r.Restore == name })
}

func finished(f *Facts, name string) *statusview.FinishedRestore {
	i := slices.IndexFunc(f.DataSets[0].Finished, func(r statusview.FinishedRestore) bool { return r.Restore == name })
	return &f.DataSets[0].Finished[i]
}

func unavailable(f *Facts, selection, reason, message string) {
	f.DataSets[0].Schedule.UnavailableRestoreTests = []api.UnavailableTest{{Select: selection, Rule: 2, Reason: reason, Message: message}}
}

func TestEachSelectionsRestoreTestIsJudgedAgainstItsOwnCadence(t *testing.T) {
	c := control(t, selecting(), ControlRestoreTest)
	if c.Status != Compliant || len(c.Evidence.Selections) != 3 || c.Evidence.RestoreTest.Restore != "orders-latest" || c.Evidence.LimitSeconds != int64((day+6*time.Hour).Seconds()) {
		t.Fatalf("%+v", c)
	}
	for i, want := range []string{"latest", "oldest", "random"} {
		if s := c.Evidence.Selections[i]; s.Select != want || s.Status != Compliant || s.RestoreTest == nil || s.RestoreTest.Restore != "orders-"+want {
			t.Errorf("%d: %+v", i, s)
		}
	}
	// one test of the same point counts for each selection it stands for
	f := selecting()
	f.DataSets[0].Finished = []statusview.FinishedRestore{{Restore: "orders-all", Mode: "drill", Phase: "Succeeded", Class: "Verified", Finished: ago(time.Hour),
		Selects: []string{"latest", "oldest", "random"}}}
	if c := control(t, f, ControlRestoreTest); c.Status != Compliant {
		t.Fatalf("%+v", c)
	}
	// a data set of a tier that tests the newest point alone is judged and reported as before
	if c := control(t, good(), ControlRestoreTest); c.Evidence.Selections != nil {
		t.Fatalf("%+v", c)
	}
}

func TestAPassingSelectionHidesNoOther(t *testing.T) {
	for _, tc := range []struct {
		name string
		brk  func(*Facts)
		want Status
		says []string
	}{
		{"oldest failed", func(f *Facts) { r := finished(f, "orders-oldest"); r.Phase, r.Class = "Failed", "PlatformError" }, NonCompliant, []string{"oldest", "orders-oldest"}},
		{"random overdue by its own cadence", func(f *Facts) { finished(f, "orders-random").Finished = ago(30 * day) }, NonCompliant, []string{"random", "more than"}},
		{"latest overdue by its own cadence", func(f *Facts) { finished(f, "orders-latest").Finished = ago(3 * day) }, NonCompliant, []string{"more than 30h0m"}},
		{"oldest never run", func(f *Facts) { without(f, "orders-oldest") }, NonCompliant, []string{"oldest", "no restore test"}},
		{"oldest never run, not yet due", func(f *Facts) { without(f, "orders-oldest"); f.DataSets[0].Created = *ago(2 * day) }, Insufficient, []string{"oldest"}},
		{"random cannot be tested", func(f *Facts) {
			unavailable(f, "random", api.ReasonPickFailed, "the manifest of the point of run r cannot be read")
		}, Insufficient,
			[]string{"random", "the manifest of the point of run r cannot be read"}},
		{"oldest never ran and cannot be tested", func(f *Facts) {
			without(f, "orders-oldest")
			unavailable(f, "oldest", api.ReasonNoEligiblePoint, "no point stays kept")
		}, NonCompliant, []string{"oldest", "no point stays kept"}},
		{"a selection this version cannot run", func(f *Facts) { unavailable(f, "median", api.ReasonUnsupportedSelection, "median is not supported") }, Insufficient,
			[]string{"median is not supported"}},
		{"oldest failed, not yet in the records", func(f *Facts) {
			f.Restores = []statusview.Restore{{Namespace: "shop", Name: "orders-oldest-2", DataSet: "orders", Mode: "drill", Created: *ago(time.Hour),
				Schedule: &api.RunSchedule{Select: "oldest"}, Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "VerifyFailed"}}}
		}, NonCompliant, []string{"oldest", "orders-oldest-2"}},
		{"a test standing for random failed, not yet in the records", func(f *Facts) {
			f.Restores = []statusview.Restore{{Namespace: "shop", Name: "orders-both", DataSet: "orders", Mode: "drill", Created: *ago(time.Hour),
				Schedule: &api.RunSchedule{Select: "oldest", Covers: []api.CoveredTest{{Select: "random"}}}, Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "VerifyFailed"}}}
		}, NonCompliant, []string{"orders-both"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := selecting()
			tc.brk(&f)
			c := control(t, f, ControlRestoreTest)
			if c.Status != tc.want {
				t.Fatalf("%s (%s), want %s", c.Status, c.Reason, tc.want)
			}
			for _, says := range tc.says {
				if !strings.Contains(c.Reason, says) {
					t.Errorf("reason %q lacks %q", c.Reason, says)
				}
			}
		})
	}
}

// A tier that tests only older points does not ask for a test of the newest one, but hides no failed one.
func TestATierWithoutTheNewestPointStillShowsItsFailedTest(t *testing.T) {
	f := selecting()
	tier := f.Declared.Tiers["gold"]
	tier.RestoreTests = tier.RestoreTests[1:]
	f.Declared.Tiers["gold"] = tier
	f.DataSets[0].Schedule.RestoreTestCadences = f.DataSets[0].Schedule.RestoreTestCadences[1:]
	without(&f, "orders-latest")
	if c := control(t, f, ControlRestoreTest); c.Status != Compliant {
		t.Fatalf("%+v", c)
	}
	f.Restores = []statusview.Restore{{Namespace: "shop", Name: "by-hand", DataSet: "orders", Mode: "drill", Created: *ago(time.Hour),
		Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "VerifyFailed"}}}
	if c := control(t, f, ControlRestoreTest); c.Status != NonCompliant || !strings.Contains(c.Reason, "by-hand") {
		t.Fatalf("%+v", c)
	}
}

// A person's restore test of an older point is none of the newest point's: failing, it breaks no control.
func TestAPersonsFailedTestOfAnOlderPointIsNotTheNewestPoints(t *testing.T) {
	f := selecting()
	f.Restores = []statusview.Restore{{Namespace: "shop", Name: "by-hand", DataSet: "orders", Mode: "drill", OlderPoint: true, Created: *ago(time.Minute),
		Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "VerifyFailed"}}}
	if c := control(t, f, ControlRestoreTest); c.Status != Compliant {
		t.Fatalf("%+v", c)
	}
}

// atSiteB is selecting with a weekly rule for the newest point's copy at site-b, whose test passed in time.
func atSiteB() Facts {
	f := selecting()
	tier := f.Declared.Tiers["gold"]
	tier.RestoreTests = append(tier.RestoreTests, statusview.TierTest{Every: 7 * day, Select: []string{"latest"}, Site: "site-b"})
	f.Declared.Tiers["gold"] = tier
	f.DataSets[0].Schedule.RestoreTestCadences = append(f.DataSets[0].Schedule.RestoreTestCadences, api.TestCadence{Tier: "gold", Select: "latest", Every: "168h", Site: "site-b"})
	f.DataSets[0].Finished = append(f.DataSets[0].Finished,
		statusview.FinishedRestore{Restore: "orders-latest-b", Mode: "drill", Phase: "Succeeded", Class: "Verified", Finished: ago(3 * day), Site: "site-b"})
	return f
}

// A test of the copy at a site is judged apart from the same selection's at the capture site: neither one's pass
// stands for the other's.
func TestACopysRestoreTestIsJudgedApart(t *testing.T) {
	c := control(t, atSiteB(), ControlRestoreTest)
	if n := len(c.Evidence.Selections); c.Status != Compliant || n != 4 || c.Evidence.RestoreTest.Restore != "orders-latest" || !strings.Contains(c.Reason, "latest at site site-b") {
		t.Fatalf("%+v", c)
	}
	if s := c.Evidence.Selections[3]; s.Select != "latest" || s.Site != "site-b" || s.RestoreTest == nil || s.RestoreTest.Restore != "orders-latest-b" || s.LimitSeconds <= int64((7*day).Seconds()) {
		t.Fatalf("%+v", s)
	}
	for name, tc := range map[string]struct {
		brk  func(*Facts)
		says string
	}{
		"never run at the site":     {func(f *Facts) { without(f, "orders-latest-b") }, "latest at site site-b: no restore test"},
		"failed at the site":        {func(f *Facts) { r := finished(f, "orders-latest-b"); r.Phase, r.Class = "Failed", "CopyUnavailable" }, "latest at site site-b: the last restore test, orders-latest-b, failed"},
		"overdue at the site":       {func(f *Facts) { finished(f, "orders-latest-b").Finished = ago(30 * day) }, "latest at site site-b: the last restore test passed"},
		"run at another site":       {func(f *Facts) { finished(f, "orders-latest-b").Site = "site-c" }, "latest at site site-b: no restore test"},
		"only the site's test left": {func(f *Facts) { without(f, "orders-latest") }, "no restore test is recorded"},
		"failed at the site, not yet in the records": {func(f *Facts) {
			f.Restores = []statusview.Restore{{Namespace: "shop", Name: "orders-b-2", DataSet: "orders", Mode: "drill", Created: *ago(time.Hour),
				Schedule: &api.RunSchedule{Select: "latest", Site: "site-b"}, Outcome: statusview.Condition{Status: metav1.ConditionFalse, Reason: "CopyUnavailable"}}}
		}, "latest at site site-b: restore test orders-b-2 did not pass"},
	} {
		t.Run(name, func(t *testing.T) {
			f := atSiteB()
			tc.brk(&f)
			if c := control(t, f, ControlRestoreTest); c.Status != NonCompliant || !strings.HasPrefix(c.Reason, tc.says) {
				t.Fatalf("%s (%s), want %s (%s)", c.Status, c.Reason, NonCompliant, tc.says)
			}
		})
	}
}
