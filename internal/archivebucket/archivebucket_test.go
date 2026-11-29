package archivebucket_test

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestEachWindowAndEachDayHasRunsOfItsOwn(t *testing.T) {
	window := at("2026-11-28T10:15:00Z")
	day := at("2026-11-27T00:00:00Z")
	for _, c := range []struct {
		run   string
		scope archivebucket.Scope
		start time.Time
	}{
		{"20261128t101500z", archivebucket.ScopeWindow, window},
		{"20261128t102229z", archivebucket.ScopeWindow, window},
		{"20261128t102230z", "", time.Time{}}, // a window's second half belongs to no run
		{"20261128t000730z", archivebucket.ScopeLate, day},
		{"20261128t001459z", archivebucket.ScopeLate, day},
		{"20261128t000000z", archivebucket.ScopeWindow, at("2026-11-28T00:00:00Z")},
	} {
		scope, start := archivebucket.RunOf(c.run)
		if scope != c.scope || !start.Equal(c.start) {
			t.Errorf("%s: %q %s", c.run, scope, start)
		}
	}
	if got := archivebucket.Runs(archivebucket.ScopeWindow, window); len(got) != 450 || got[0] != "20261128t101500z" || got[449] != "20261128t102229z" {
		t.Errorf("window runs %d %v", len(got), got[:1])
	}
	if got := archivebucket.Runs(archivebucket.ScopeLate, day); len(got) != 450 || got[0] != "20261128t000730z" {
		t.Errorf("late runs %d %v", len(got), got[:1])
	}
}

func TestAWindowKeepsTheDaysAroundItsOwnAndTheLateRunTheRest(t *testing.T) {
	day := at("2026-11-28T00:00:00Z")
	if !archivebucket.InWindowScope(day, at("2026-11-27T00:00:00Z")) || !archivebucket.InWindowScope(day, at("2026-11-29T00:00:00Z")) ||
		archivebucket.InWindowScope(day, at("2026-11-26T00:00:00Z")) || archivebucket.InWindowScope(day, at("2026-11-30T00:00:00Z")) {
		t.Fatal("a window covers the event dates of its own day, the day before and the day after")
	}
	if p, ok := archivebucket.DateOf("events/source_cluster=production/2026/11/26/1795-x.log.gz", "events/source_cluster=production/"); !ok || !p.Equal(at("2026-11-26T00:00:00Z")) {
		t.Fatalf("date %s %v", p, ok)
	}
	if _, ok := archivebucket.DateOf("events/source_cluster=production/2026/13/26/x", "events/source_cluster=production/"); ok {
		t.Fatal("no date")
	}
}

func TestATarHoldsEveryVersionWithItsID(t *testing.T) {
	var buf bytes.Buffer
	w := archivebucket.NewWriter(&buf)
	entries := []archivebucket.Entry{
		{Key: "events/source_cluster=hub/2026/11/28/1-a.log.gz", Version: "v1", Size: 3, Modified: at("2026-11-28T10:15:01Z")},
		{Key: "events/source_cluster=hub/2026/11/28/1-a.log.gz", Version: "v2", Size: 0, Modified: at("2026-11-28T10:16:00Z")},
	}
	if err := w.Add(entries[0], strings.NewReader("abc")); err != nil {
		t.Fatal(err)
	}
	if err := w.Add(entries[1], strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if err := archivebucket.NewWriter(io.Discard).Add(archivebucket.Entry{Key: "k", Version: "v", Size: 5}, strings.NewReader("ab")); err == nil {
		t.Fatal("a body shorter than its size is refused")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var got []archivebucket.Entry
	n, size, err := archivebucket.Read(&buf, func(e archivebucket.Entry, body io.Reader) error {
		b, _ := io.ReadAll(body)
		if int64(len(b)) != e.Size {
			t.Errorf("%s: %d bytes", e.Key, len(b))
		}
		got = append(got, e)
		return nil
	})
	if err != nil || n != 2 || size != 3 {
		t.Fatalf("read %d %d %v", n, size, err)
	}
	for i, e := range got {
		if e.Key != entries[i].Key || e.Version != entries[i].Version || !e.Modified.Equal(entries[i].Modified) {
			t.Errorf("entry %d: %+v", i, e)
		}
	}
}
