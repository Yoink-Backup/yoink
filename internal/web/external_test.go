package web

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// external is a data set whose points someone else makes, listed a minute ago: 336 points, the newest 20 minutes old,
// made every hour.
func external(change func(*statusview.ExternalPoints)) dataSetRecord {
	x := &statusview.ExternalPoints{Policy: "database-snapshots", ResourceID: "db-1", Location: "region-a", Points: 336, StoredBytes: 900 * gb,
		Newest: measured(20 * time.Minute), Oldest: measured(14 * 24 * time.Hour), Every: "1h", Retention: "14d", LastListed: measured(time.Minute)}
	if change != nil {
		change(x)
	}
	d := statusview.DataSet{Namespace: "shop", Name: "orders-snapshots", External: true, ExternalPoints: x,
		Binding: &statusview.ProcedureBinding{State: "Pending", Subject: statusview.ResourceRef{Kind: "Database", Name: "orders"}}}
	return dataSetRecord{Cluster: "east", DataSet: d, Health: assessHealth(d, procedureEvidence{}, time.Now())}
}

// A data set of external points is never Protected, however fresh its points are: the platform only observes them.
// It takes a colour of the severity scale only when a person should act: its listing fails, its maker's schedule is
// off, points were removed early, it has no point, or its newest point is older than its schedule allows.
func TestExternalPointsAreObservedAndNeverProtected(t *testing.T) {
	for name, c := range map[string]struct {
		change                func(*statusview.ExternalPoints)
		tone, label, sentence string
		attention             bool
	}{
		"fresh points":     {nil, "off", "Observed", "336 points", false},
		"a failed listing": {func(x *statusview.ExternalPoints) { x.ListError = "list step 1 failed with exit code 3" }, "warn", "Listing failed", "exit code 3", true},
		"a schedule off":   {func(x *statusview.ExternalPoints) { x.ScheduleDisabled = true }, "warn", "Schedule off", "switched off", true},
		"an old newest":    {func(x *statusview.ExternalPoints) { x.Newest = measured(4 * time.Hour) }, "warn", "Overdue", "every hour", true},
		"no point":         {func(x *statusview.ExternalPoints) { x.Points, x.Newest, x.Oldest = 0, nil, nil }, "warn", "No point", "holds no point", true},
		"never listed":     {func(x *statusview.ExternalPoints) { *x = statusview.ExternalPoints{Policy: "database-snapshots"} }, "off", "Not listed yet", "database-snapshots", false},
		"points removed":   {func(x *statusview.ExternalPoints) { x.RemovedEarly = 2 }, "warn", "Points removed early", "2 points", true},
		"an observed prefix": {func(x *statusview.ExternalPoints) {
			*x = statusview.ExternalPoints{Source: "the objects under events/ in bucket b at site a", ExpectedEvery: "30m", Newest: measured(10 * time.Minute), LastListed: measured(time.Minute), Location: "a"}
		}, "off", "Observed", "10 min", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := external(c.change)
			s := r.State()
			if s.Tone != c.tone || s.Label != c.label || !strings.Contains(s.Sentence, c.sentence) {
				t.Fatalf("%+v", s)
			}
			if s.Label == "Protected" || s.Tone == "ok" || s.StatusKey() == "ok" {
				t.Fatalf("external points pass for protection: %+v", s)
			}
			if got := r.Health.Rank() < 2; got != c.attention {
				t.Fatalf("needs attention %v, want %v (%+v)", got, c.attention, r.Health)
			}
			if !strings.Contains(s.Sentence, "not a backup") && s.Tone == "off" && s.Label == "Observed" {
				t.Fatalf("the sentence does not say that the points are no backup: %s", s.Sentence)
			}
		})
	}
}

// The summary of such a data set shows its points in a card of their own, with what they are not: locked, or a
// backup of the platform's. It shows no backup and no restore test, since the platform makes neither.
func TestTheSummaryOfExternalPointsSaysWhatTheyAreNot(t *testing.T) {
	display := pages(place{})
	var out bytes.Buffer
	if err := display.ExecuteTemplate(&out, "dataset-external", external(nil)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="external-points"`, "Not locked", "336", "900 GB", "region-a", "every hour", "<code>database-snapshots</code>", "<code>db-1</code>", "counts them as no backup"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the card lacks %s:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), `class="badge ok"`) {
		t.Errorf("the card shows external points as healthy protection:\n%s", out.String())
	}
}

// The card lists the newest finished restores of the points, which the DataSet's status keeps after their Restores
// are deleted: who asked, which point, how it ended, what became of the copy and how long it was exposed.
func TestTheCardListsTheFinishedRestoresOfExternalPoints(t *testing.T) {
	display := pages(place{})
	exposed := int64(120)
	r := external(func(x *statusview.ExternalPoints) {
		x.Restores = []statusview.ExternalRestore{
			{Restore: "db-snapshots-test-latest-1", Mode: "drill", Finished: measured(time.Hour), Phase: "Succeeded", Point: "snap-2", Copy: "yoink-copy-0a1b2c3d4e5f", ExposedSeconds: &exposed, Released: measured(time.Hour)},
			{Restore: "db-snapshots-x", Mode: "beside", RequestedBy: "alex@example.com", Finished: measured(time.Minute), Phase: "Failed", Point: "snap-3", Unreleased: "a copy named yoink-copy-ffffffffffff may exist"},
		}
	})
	var out bytes.Buffer
	if err := display.ExecuteTemplate(&out, "dataset-external", r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="external-restores"`, "db-snapshots-test-latest-1", "a tier's rule", "alex@example.com", "<code>snap-2</code>", "removed", "at most 120 s",
		"Not released", "a copy named yoink-copy-ffffffffffff may exist", `<span class="badge warn">Failed</span>`, "separate copy"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the card lacks %s:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), `class="badge ok"`) {
		t.Errorf("the card shows external points as healthy protection:\n%s", out.String())
	}
}
