package copier_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// stood is a copier with its stand-in object storage.
type stood struct {
	*copier.Copier
	srv *s3test.Server
}

// snapshotPoints counts the snapshot repository's complete points in the second region.
func snapshotPoints(t *testing.T, srv *s3test.Server) int {
	t.Helper()
	listed, err := srv.Client("region-b", "restore").List(context.Background(), "b-r30", "")
	if err != nil {
		t.Fatal(err)
	}
	return len(repository.Catalog(listed)[snapshots.DataSet("lab")])
}

// ticking is a clock that moves on by step at every reading of the copier's, so a pass's work takes time the copier
// can see; the object storage reads it without moving it.
type ticking struct {
	mu   sync.Mutex
	now  time.Time
	step time.Duration
}

func (t *ticking) Now() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.now = t.now.Add(t.step)
	return t.now
}

func (t *ticking) peek() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.now
}

// archiveAndSnapshots is a stand with an archive bucket whose scan holds many windows and a snapshot repository, and a
// copier of both whose clock ticks.
func archiveAndSnapshots(t *testing.T, start time.Time) (*stood, *recipients, *ticking) {
	t.Helper()
	srv := archiveStand(t, start)
	srv.AddBucket("snaps", "region-a", 30, map[string][]string{"copier": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion}})
	srv.AddBucket("b-r30", "region-b", 30, map[string][]string{"copier": {s3test.Put, s3test.List}, "restore": {s3test.Get, s3test.List}})
	srv.AddBucket("b-r60", "region-b", 60, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}, "restore": {s3test.Get, s3test.List}})
	for day := 0; day < 3; day++ {
		for i := 0; i < 24; i++ {
			at := start.Add(-time.Duration(day)*24*time.Hour - time.Duration(i)*time.Hour - time.Hour)
			srv.Store("archive", "events/source=inner/"+at.Format("2006/01/02")+"/"+at.Format("150405")+".log.gz", []byte("e"), at, nil)
		}
	}
	srv.Store("snaps", "repo/data-1", []byte("one"), start.Add(-2*time.Hour), nil)
	srv.Store("snaps", "repo/index.latest", []byte("1"), start.Add(-2*time.Hour), nil)
	clock := &ticking{now: start, step: time.Second}
	srv.Now = clock.peek
	p := config.Platform{Cluster: "lab", ArchiveBuckets: []config.ArchiveBucket{archive}, SnapshotRepositories: []config.SnapshotRepository{snapshots}}
	c := copierOf(srv, p, placementtest.Read(t, spec("archive", "snapshots")))
	r := newRecipients()
	c.Recipients, c.ScanDays, c.Now = r, 3, clock.Now
	return &stood{c, srv}, r, clock
}

// A pass starts no work after its deadline: what it left counts as deferred, not failed, and the next pass takes it.
// Each part of the pass gets a share of the time left, so an archive's backlog does not keep the snapshot repository's
// point from being made.
func TestAPassStopsAtItsDeadlineAndEveryPartGetsItsShare(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	c, r, clock := archiveAndSnapshots(t, start)
	// far less time than the archive's 3 days of windows take, at a second per reading of the clock
	c.Deadline = clock.Now().Add(time.Minute)
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatalf("a deferred pass is no failure: %v", err)
	}
	if res.Deferred == 0 {
		t.Fatalf("the archive's backlog is not finished in a minute, but nothing is deferred: %+v", res)
	}
	got := backups(t, c.srv, r.ids["logs"])
	if len(got) == 0 {
		t.Fatal("the archive got no share of the pass")
	}
	if snapshotPoints(t, c.srv) != 1 {
		t.Fatal("the snapshot repository got no share of the pass: its point is not made")
	}
	first := len(got)
	// later passes, each with its own deadline, take the rest
	for pass := 0; pass < 200 && res.Deferred > 0; pass++ {
		c.Deadline = clock.Now().Add(time.Minute)
		if res, err = c.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if res.Deferred != 0 {
		t.Fatalf("the passes never finished: %+v", res)
	}
	if n := len(backups(t, c.srv, r.ids["logs"])); n <= first {
		t.Fatalf("the later passes copied no more windows: %d after %d", n, first)
	}
}

// A pass whose deadline has passed copies nothing and fails nothing.
func TestAPassPastItsDeadlineCopiesNothing(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	c, _, clock := archiveAndSnapshots(t, start)
	c.Deadline = clock.Now().Add(-time.Minute)
	res, err := c.Once(context.Background())
	if err != nil || res.Copied != 0 || res.Failed != 0 || res.Deferred == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, k := range c.srv.Keys("b-r397") {
		if strings.Contains(k, "backups/") {
			t.Fatalf("copied after the deadline: %s", k)
		}
	}
}

// A part that finishes early leaves its time to the parts that deferred work: the pass goes round them again while
// its budget lasts, so a backlog in one part takes the time the others did not need instead of the pass ending early.
func TestAPassGivesTheTimeLeftToThePartsThatDeferred(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	c, r, clock := archiveAndSnapshots(t, start)
	deadline := clock.Now().Add(2 * time.Minute)
	c.Deadline = deadline
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Deferred == 0 {
		t.Fatalf("the archive's backlog fits two minutes; the test needs more of it: %+v", res)
	}
	if left := deadline.Sub(clock.peek()); left > 10*time.Second {
		t.Fatalf("the pass ended %s before its deadline although work was deferred", left)
	}
	if len(backups(t, c.srv, r.ids["logs"])) == 0 || snapshotPoints(t, c.srv) != 1 {
		t.Fatal("a part got no share")
	}
}
