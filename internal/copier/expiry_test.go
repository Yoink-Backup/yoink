package copier_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// started is when the runs of these tests start.
var started = time.Date(2026, 11, 26, 1, 8, 0, 0, time.UTC)

const day = 24 * time.Hour

// expire removes from each bucket what its lifecycle rule would: every object whose lock ended.
func expire(srv *s3test.Server, buckets ...string) {
	for _, b := range buckets {
		for _, k := range srv.Keys(b) {
			if until := srv.Object(b, k).LockUntil; !until.After(srv.Now()) {
				delete(srv.Buckets[b].Objects, k)
			}
		}
	}
}

func pass(t *testing.T, srv *s3test.Server) {
	t.Helper()
	if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Two buckets' lifecycle rules run at different times: once the copy's has removed an expired point and the source's
// not yet, the copy lacks a point its source holds. Writing it again would lock it for the store's days once more.
func TestAPointThatExpiredAtTheCopyIsNotCopiedAgain(t *testing.T) {
	srv := stand(t)
	now := started.Add(time.Hour)
	srv.Now = func() time.Time { return now }
	run := repository.NewRun(started)
	backup(t, srv, run, true)
	pass(t, srv)
	if len(srv.Keys("b-r30")) == 0 {
		t.Fatal("nothing copied")
	}
	now = started.Add(32 * day)
	expire(srv, "b-r30")
	pass(t, srv)
	if keys := srv.Keys("b-r30"); len(keys) != 0 {
		t.Fatalf("copied again, locked until %s: %v", srv.Object("b-r30", keys[0]).LockUntil, keys)
	}
}

// A point that references shared objects is not written again in part either: its parts would be locked anew while
// its manifest waits for objects whose own lock ends too soon.
func TestAnExpiredPointWithReferencesWritesNothing(t *testing.T) {
	srv := stand(t)
	now := started.Add(time.Hour)
	srv.Now = func() time.Time { return now }
	id := repository.NewObjectID()
	run := repository.NewRun(started)
	bucketRun(t, srv, run, []string{id}, []string{id})
	pass(t, srv)
	objects := srv.Keys("b-r60")
	now = started.Add(32 * day)
	expire(srv, "b-r30", "b-r60")
	pass(t, srv)
	if keys := srv.Keys("b-r30"); len(keys) != 0 || !slices.Equal(srv.Keys("b-r60"), objects) {
		t.Fatalf("written again: %v", keys)
	}
}

// copies passes over the placement at at and answers its result.
func copies(t *testing.T, srv *s3test.Server, spec placementtest.Spec, at time.Time) copier.Result {
	t.Helper()
	srv.Now = func() time.Time { return at }
	res, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, spec)).Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func expiryManifest(t *testing.T, run string) string {
	return part(t, ds, run, repository.ManifestName)
}

// A copy added to a plan gets the points that are younger than the stores' days, each locked for the store's days from
// the copier's write, and none that is past them, whether or not a lifecycle rule has removed it from the source.
func TestAnAddedCopyGetsThePointsInsideTheirRetention(t *testing.T) {
	for age, want := range map[time.Duration]bool{20 * day: true, 30*day - time.Second: true, 30 * day: false, 40 * day: false} {
		srv := chainStand(t)
		run := repository.NewRun(started)
		srv.Now = func() time.Time { return started }
		backup(t, srv, run, true)
		now := started.Add(age)
		res := copies(t, srv, chain(), now)
		o := srv.Object("c-r30", expiryManifest(t, run))
		switch {
		case want && (o == nil || !o.LockUntil.Equal(now.AddDate(0, 0, 30))):
			t.Errorf("at %s: not copied, or with another lock: %+v", age, res)
		case !want && (o != nil || srv.Object("b-r30", expiryManifest(t, run)) != nil || res.Expired != 2 || res.Waiting != 0):
			t.Errorf("at %s: copied, or not counted as expired: %+v", age, res)
		}
	}
}

// The fewer days of the two stores count: a copy does not take a point its own store would have let go of already,
// which a source that locks longer still holds, nor one whose source's days are over.
func TestTheShorterOfTheTwoStoresDaysBoundsACopy(t *testing.T) {
	for _, longer := range []string{"region-a", "region-b"} {
		srv := stand(t)
		run := repository.NewRun(started)
		srv.Now = func() time.Time { return started }
		backup(t, srv, run, true)
		s := spec()
		st := s.Sites[longer]["r30"]
		st.Days = 45
		s.Sites[longer]["r30"] = st
		if res := copies(t, srv, s, started.Add(31*day)); res.Expired != 1 || len(srv.Keys("b-r30")) != 0 {
			t.Errorf("%s locks longer: %+v, %v", longer, res, srv.Keys("b-r30"))
		}
	}
}

// What a lifecycle rule has removed of an expired point at the source is waited for no longer, and nothing of the rest
// is written.
func TestAPointPartlyRemovedAtItsSourceIsLeft(t *testing.T) {
	srv := stand(t)
	run := repository.NewRun(started)
	srv.Now = func() time.Time { return started }
	backup(t, srv, run, true)
	remove(srv, part(t, ds, run, "data/00001.age"), "a-r30")
	if res := copies(t, srv, spec(), started.Add(31*day)); res.Waiting != 0 || res.Failed != 0 || len(srv.Keys("b-r30")) != 0 {
		t.Fatalf("%+v, %v", res, srv.Keys("b-r30"))
	}
}

// The age is the point's: objects it shares with earlier points are older than it, and go with it all the same.
func TestAYoungPointIsCopiedWithObjectsOlderThanItsStoresDays(t *testing.T) {
	srv := stand(t)
	stored := started
	srv.Now = func() time.Time { return stored }
	id := repository.NewObjectID()
	bucketRun(t, srv, repository.NewRun(stored), []string{id}, []string{id})
	later := stored.Add(29 * day)
	srv.Now = func() time.Time { return later }
	run := repository.NewRun(later)
	bucketRun(t, srv, run, []string{id}, nil)
	copies(t, srv, spec(), stored.Add(45*day))
	if manifestIn(srv, "b-r30", run) == nil || len(srv.Keys("b-r60")) != 1 {
		t.Fatalf("not copied: %v %v", srv.Keys("b-r30"), srv.Keys("b-r60"))
	}
}

// A record's age is that of its source object: a record whose lock ran out is not written again either.
func TestAnExpiredRecordIsNotCopiedAgain(t *testing.T) {
	srv := stand(t)
	old, young := ds.Prefix()+"records/drill/2026/11/26/old.json", ds.Prefix()+"records/drill/2026/11/26/young.json"
	srv.Store("a-r730", old, []byte(`{}`), started, nil)
	srv.Store("a-r730", young, []byte(`{}`), started.Add(day), nil)
	res := copies(t, srv, spec(), started.Add(730*day))
	if keys := srv.Keys("b-r730"); !slices.Equal(keys, []string{young}) || res.Expired != 1 {
		t.Fatalf("%+v, %v", res, keys)
	}
}
