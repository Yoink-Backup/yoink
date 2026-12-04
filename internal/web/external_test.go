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
		"points removed": {func(x *statusview.ExternalPoints) {
			x.RemovedEarly = 2
			x.LastRemovedEarly = measured(15 * time.Minute)
		}, "warn", "Points removed early", "2 points", true},
		"past removals":        {func(x *statusview.ExternalPoints) { x.RemovedEarly = 2; x.LastRemovedEarly = measured(2 * time.Hour) }, "off", "Observed", "336 points", false},
		"legacy removal count": {func(x *statusview.ExternalPoints) { x.RemovedEarly = 2 }, "off", "Observed", "336 points", false},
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
			if c.attention && r.Health.ExternalWarning != c.label {
				t.Fatalf("overview label %q, want %q", r.Health.ExternalWarning, c.label)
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
	if err := display.ExecuteTemplate(&out, "dataset-external", dataSetPage{Record: external(nil)}); err != nil {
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
	took := int64(200)
	r := external(nil)
	r.Finished = []statusview.FinishedRestore{
		{Restore: "db-snapshots-test-latest-1", Mode: "drill", Finished: measured(time.Hour), Phase: "Succeeded", Point: "snap-2", Copy: "yoink-copy-0a1b2c3d4e5f", Seconds: &took, ExposedSeconds: &exposed, Released: measured(time.Hour)},
		{Restore: "db-snapshots-x", Mode: "beside", RequestedBy: "alex@example.com", Reason: "the state before the upgrade", Finished: measured(time.Minute), Phase: "Failed", Point: "snap-3", Unreleased: "a copy named yoink-copy-ffffffffffff may exist"},
	}
	var out bytes.Buffer
	if err := display.ExecuteTemplate(&out, "dataset-external", dataSetPage{Record: r}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="finished-restores"`, "db-snapshots-test-latest-1", "a tier's rule", "alex@example.com", "the state before the upgrade", "3 min 20 s", "<code>snap-2</code>", "removed", "exposed beyond its allowed addresses for 2 min",
		"Not released", "a copy named yoink-copy-ffffffffffff may exist", `<span class="badge fail">Failed</span>`, "separate copy"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the card lacks %s:\n%s", want, out.String())
		}
	}
	// a restore's outcome takes the scale like every state; nothing else in the card looks like healthy protection
	if n := strings.Count(out.String(), `class="badge ok"`); n != 1 || !strings.Contains(out.String(), `<span class="badge ok">Passed</span>`) {
		t.Errorf("the card shows %d green pills, not the one of the restore test that passed:\n%s", n, out.String())
	}
}

// A Sealed data set's page lists its newest finished restores too, from the records its status keeps: a restore test
// that passed, how long it took and how old its data was, and a person's restore with its reason.
func TestTheSummaryListsTheFinishedRestoresOfASealedDataSet(t *testing.T) {
	display := pages(place{})
	took, age := int64(95), int64(3*3600)
	finished := []statusview.FinishedRestore{
		{Restore: "orders-test-latest-1", Mode: "drill", Tier: "t1", Finished: measured(time.Hour), Phase: "Succeeded", Point: "sha256:aa", Seconds: &took, DataAgeSeconds: &age},
		{Restore: "orders-copy", Mode: "beside", RequestedBy: "alex@example.com", Reason: "compare the rows of last week", Finished: measured(time.Minute), Phase: "Failed", Point: "sha256:bb", Copy: "orders-copy-1"},
	}
	var out bytes.Buffer
	record := dataSetRecord{DataSet: statusview.DataSet{Finished: finished}, RunHrefs: map[string]string{"orders-copy": "/runs/orders-copy"}}
	if err := display.ExecuteTemplate(&out, "dataset-finished", dataSetPage{Record: record}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`<h2 id="finished-title">Finished restores</h2>`, "orders-test-latest-1", "restore test", "a tier's rule", "1 min 35 s", "3 h", "separate copy <code>orders-copy-1</code>",
		"alex@example.com", "compare the rows of last week", `<a href="/runs/orders-copy"><code>orders-copy</code></a>`, `<code>orders-test-latest-1</code><small`, `<span class="badge fail">Failed</span>`, `<span class="badge ok">Passed</span>`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the card lacks %s:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "points' maker") {
		t.Errorf("a Sealed data set's restores name no maker:\n%s", out.String())
	}
}

// The card lists the copies restores made that are not dealt with, which the DataSet's status keeps after their
// Restores are deleted: which copy, whether it is shown reachable only privately, and why it is still there.
func TestTheCardListsTheCopiesThatAreNotDealtWith(t *testing.T) {
	display := pages(place{})
	r := external(func(x *statusview.ExternalPoints) {
		x.OpenCopies = []statusview.ExternalCopy{
			{CopyName: "yoink-copy-0a1b2c3d4e5f", Restore: "db-snapshots-x", PublicSince: measured(time.Hour), Unreleased: "the restore Job ended without a report"},
			{CopyName: "yoink-copy-ffffffffffff", Restore: "db-snapshots-y", ID: "copy-7", Finished: measured(time.Minute), Unreleased: "release attempt 3 failed"},
		}
	})
	var out bytes.Buffer
	if err := display.ExecuteTemplate(&out, "dataset-external", dataSetPage{Record: r}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="external-copies"`, "<code>yoink-copy-0a1b2c3d4e5f</code>", "Not shown private", "the restore Job ended without a report", "did not end, or still runs",
		"copy-7", "only privately", "release attempt 3 failed"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the card lacks %s:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := display.ExecuteTemplate(&out, "dataset-external", dataSetPage{Record: external(nil)}); err != nil || strings.Contains(out.String(), `id="external-copies"`) {
		t.Fatalf("a data set without such a copy lists some: %v", err)
	}
}

func TestExternalRestoreHistoryShowsTheNewestFewAndLinksToAll(t *testing.T) {
	display := pages(place{})
	record := external(nil)
	for _, name := range []string{"oldest", "second", "third", "newest"} {
		record.Finished = append(record.Finished, statusview.FinishedRestore{Restore: name, Phase: "Succeeded"})
	}
	for _, all := range []bool{false, true} {
		var out bytes.Buffer
		if err := display.ExecuteTemplate(&out, "dataset-summary", dataSetPage{Record: record, ShowAll: all}); err != nil {
			t.Fatal(err)
		}
		html := out.String()
		if strings.Contains(html, "<code>oldest</code>") != all {
			t.Errorf("show all %v: wrong visibility for oldest restore", all)
		}
		names := []string{"newest", "third", "second"}
		href := record.Page() + "?show=all#finished-restores"
		if all {
			names = append(names, "oldest")
			href = record.Page() + "#finished-restores"
		}
		if !strings.Contains(html, `href="`+href+`"`) {
			t.Errorf("show all %v: missing link to %s", all, href)
		}
		last := -1
		for _, name := range names {
			at := strings.Index(html, "<code>"+name+"</code>")
			if at <= last {
				t.Fatalf("show all %v: restore %s missing or out of order", all, name)
			}
			last = at
		}
	}
}
