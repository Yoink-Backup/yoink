package copier_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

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

// backlog is a stand whose capture copy holds many points the remote copy lacks and a record the remote records lack,
// and a copier of the pair whose clock ticks.
func backlog(t *testing.T, start time.Time) (*s3test.Server, *copier.Copier, *ticking) {
	t.Helper()
	srv := stand(t)
	clock := &ticking{now: start, step: time.Second}
	srv.Now = clock.peek
	for i := range 40 {
		backup(t, srv, start.Add(-time.Duration(i+1)*time.Hour).Format("20060102t150405z"), true)
	}
	// a record an earlier version wrote
	record := ds.Prefix() + "records/drill/" + start.Add(-time.Hour).Format("2006/01/02/20060102t150405z") + ".json"
	srv.Store("a-r730", record, []byte(`{"result":"PASS"}`), start, nil)
	c := newCopier(t, srv)
	c.Now = clock.Now
	return srv, c, clock
}

// remotePoints counts the points the remote copy holds.
func remotePoints(t *testing.T, srv *s3test.Server) int {
	t.Helper()
	n := 0
	for _, k := range srv.Keys("b-r30") {
		if strings.HasSuffix(k, "/"+repository.ManifestName) {
			n++
		}
	}
	return n
}

// A pass starts no work after its deadline: what it left counts as deferred, not failed, and the next pass takes it.
// Each part of the pass gets a share of the time left, so a plan copy's backlog does not keep the records from theirs.
func TestAPassStopsAtItsDeadlineAndEveryPartGetsItsShare(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, c, clock := backlog(t, start)
	// far less time than 40 points take, at a second per reading of the clock
	c.Deadline = clock.Now().Add(time.Minute)
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatalf("a deferred pass is no failure: %v", err)
	}
	if res.Deferred == 0 {
		t.Fatalf("the backlog is not finished in a minute, but nothing is deferred: %+v", res)
	}
	first := remotePoints(t, srv)
	if first == 0 {
		t.Fatal("the plan's copy got no share of the pass")
	}
	if len(srv.Keys("b-r730")) != 1 {
		t.Fatal("the records got no share of the pass")
	}
	// later passes, each with its own deadline, take the rest
	for pass := 0; pass < 200 && res.Deferred > 0; pass++ {
		c.Deadline = clock.Now().Add(time.Minute)
		if res, err = c.Once(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if res.Deferred != 0 || remotePoints(t, srv) != 40 {
		t.Fatalf("the passes never finished: %+v, %d of 40 points after %d", res, remotePoints(t, srv), first)
	}
}

// A pass whose deadline has passed copies nothing and fails nothing.
func TestAPassPastItsDeadlineCopiesNothing(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, c, clock := backlog(t, start)
	c.Deadline = clock.Now().Add(-time.Minute)
	res, err := c.Once(context.Background())
	if err != nil || res.Copied != 0 || res.Failed != 0 || res.Deferred == 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if keys := append(srv.Keys("b-r30"), srv.Keys("b-r730")...); len(keys) != 0 {
		t.Fatalf("copied after the deadline: %v", keys)
	}
}

// A part that finishes early leaves its time to the parts that deferred work: the pass goes round them again while
// its budget lasts, so a backlog in one part takes the time the others did not need instead of the pass ending early.
func TestAPassGivesTheTimeLeftToThePartsThatDeferred(t *testing.T) {
	start := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, c, clock := backlog(t, start)
	deadline := clock.Now().Add(2 * time.Minute)
	c.Deadline = deadline
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Deferred == 0 {
		t.Fatalf("the plan copy's backlog fits two minutes; the test needs more of it: %+v", res)
	}
	// the records need a moment of their half: the plan copy takes the rest in a later round
	if left := deadline.Sub(clock.peek()); left > 10*time.Second {
		t.Fatalf("the pass ended %s before its deadline although work was deferred", left)
	}
	if remotePoints(t, srv) == 0 || len(srv.Keys("b-r730")) != 1 {
		t.Fatal("a part got no share")
	}
}
