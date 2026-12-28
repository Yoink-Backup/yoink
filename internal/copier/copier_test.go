package copier_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var ds = repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}

// spec is the two-site placement (placementtest.Pair) whose plan pair the tiers t0, t1 and t2 name.
func spec() placementtest.Spec {
	s := placementtest.Pair()
	pair := s.Plans["pair"]
	pair.Tiers = []string{"t0", "t1", "t2"}
	s.Plans["pair"] = pair
	return s
}

// pairBuckets adds the pair's buckets: the writer's at region-a, the copier's at region-b.
func pairBuckets(srv *s3test.Server) {
	in := map[string][]string{"writer": {s3test.Put, s3test.Get, s3test.List}, "copier": {s3test.Get, s3test.List}}
	out := map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}}
	for class, days := range map[string]int{"r30": 30, "r60": 60, "r730": 730} {
		srv.AddBucket("a-"+class, "region-a", days, in)
		srv.AddBucket("b-"+class, "region-b", days, out)
	}
}

func stand(t *testing.T) *s3test.Server {
	t.Helper()
	srv := s3test.New(map[string]string{"writer": "w", "copier": "c"})
	t.Cleanup(srv.Close)
	pairBuckets(srv)
	// the clock stands a day after the runs these tests write: a point past its stores' days is copied no more
	srv.Now = func() time.Time { return time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC) }
	// no key may change a retention or a legal hold: an attempt fails the pass
	srv.LockHeadersNeedRights = true
	return srv
}

// copierOf is a copier of the placement, reading every store with the stand-in's copier key of the store's region.
func copierOf(srv *s3test.Server, p config.Platform, pl placement.Placement) *copier.Copier {
	return &copier.Copier{
		Platform: p, Placement: pl,
		Store: func(_ string, st placement.Store) (store.Store, error) {
			return srv.Client(st.Region, "copier").Bucket(st.Bucket), nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return srv.Now() },
	}
}

func newCopier(t *testing.T, srv *s3test.Server) *copier.Copier {
	return copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, spec()))
}

func backup(t *testing.T, srv *s3test.Server, run string, commit bool) {
	t.Helper()
	escrow, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{escrow.Recipient().String()})
	c := srv.Client("region-a", "writer")
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := ds.ObjectKey(run, name)
		return c.Put(ctx, "a-r30", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body), "If-None-Match": "*"})
	}
	payload, err := repository.Write(context.Background(), bytes.NewReader(bytes.Repeat([]byte("x"), 2500)), recipients, upload, 1000, "format-of-an-earlier-engine")
	if err != nil {
		t.Fatal(err)
	}
	if commit {
		m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "T2", Recipients: []string{escrow.Recipient().String()}, Payload: payload}
		if err := repository.Commit(context.Background(), m, upload); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheCopyGetsTheClassesLockFromItsBucketWithoutLockHeaders(t *testing.T) {
	srv := stand(t)
	// the copier holds no retention right: once the provider checks lock headers against it, a copy that sent them
	// would be refused, so the copy's lock must come from the second region's bucket alone
	srv.LockHeadersNeedRights = true
	now := time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC)
	srv.Now = func() time.Time { return now }
	backup(t, srv, "20261124t040000z", true)
	backup(t, srv, "20261124t080000z", false)                                                   // still being written: its parts, no manifest
	record := "steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t050000z.json" // a record an earlier version wrote
	srv.Store("a-r730", record, []byte(`{"result":"PASS"}`), time.Now(), nil)
	// a worker gave its upload a lock of an hour: the copy gets the class's lock all the same
	short := "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00001.age"
	srv.Object("a-r30", short).LockUntil = now.Add(time.Hour)
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Copied != 2 || res.Waiting != 0 { // the complete point and the record; the other is no point yet
		t.Fatalf("%+v: %v", res, srv.Keys("b-r30"))
	}
	for _, bucket := range []string{"b-r30", "b-r730"} {
		days := map[string]int{"b-r30": 30, "b-r730": 730}[bucket]
		for _, k := range srv.Keys(bucket) {
			o := srv.Object(bucket, k)
			if o.LockMode != "COMPLIANCE" || !o.LockUntil.Equal(now.AddDate(0, 0, days)) {
				t.Fatalf("%s/%s: %s until %s", bucket, k, o.LockMode, o.LockUntil)
			}
			if !bytes.Equal(o.Body, srv.Object("a"+strings.TrimPrefix(bucket, "b"), k).Body) {
				t.Fatalf("%s is not the same ciphertext", k)
			}
		}
	}
	for _, k := range srv.Keys("b-r30") {
		if strings.Contains(k, "20261124t080000z") {
			t.Fatalf("%s of a run without its manifest", k)
		}
	}
	again, err := newCopier(t, srv).Once(context.Background())
	if err != nil || again.Copied != 0 {
		t.Fatalf("a second pass copied %+v %v", again, err)
	}
}

func TestAManifestWaitsForItsParts(t *testing.T) {
	srv := stand(t)
	backup(t, srv, "20261124t040000z", true)
	// the copier may not read one part (a policy fault, say): the backup's manifest waits in the first region
	missing := "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00002.age"
	body := srv.Object("a-r30", missing).Body
	srv.Object("a-r30", missing).Body = nil
	delete(srv.Buckets["a-r30"].Objects, missing)
	res, _ := newCopier(t, srv).Once(context.Background())
	if res.Waiting != 1 {
		t.Fatalf("%+v", res)
	}
	for _, k := range srv.Keys("b-r30") {
		if strings.HasSuffix(k, "manifest.json") {
			t.Fatal("a manifest before its parts")
		}
	}
	srv.Store("a-r30", missing, body, time.Now(), nil)
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil || res.Copied != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// A capture that ended before its seal leaves its checkpoint in its run's directory without a manifest: no point,
// which the copier never copies, while a point's own checkpoint goes with the point.
func TestAnUnfinishedRunsCheckpointIsNeverCopied(t *testing.T) {
	srv := stand(t)
	checkpoint := func(run string) string {
		key, err := ds.ObjectKey(run, repository.CheckpointName(0))
		if err != nil {
			t.Fatal(err)
		}
		srv.Store("a-r30", key, []byte("sealed index"), time.Now(), nil)
		return key
	}
	unfinished := checkpoint("20261124t080000z")
	backup(t, srv, "20261124t040000z", true)
	sealed := checkpoint("20261124t040000z")
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil || res.Copied != 1 || res.Waiting != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if srv.Object("b-r30", unfinished) != nil || srv.Object("b-r30", sealed) == nil {
		t.Fatalf("copied %v", srv.Keys("b-r30"))
	}
}

// chain is a three-site placement: the default tier t2's plan chain keeps primary at region-a, second at region-b from
// primary, and third at region-c from second or else primary.
func chain() placementtest.Spec {
	s := placementtest.Pair()
	s.Sites["region-c"] = map[string]placementtest.Store{"r30": {Bucket: "c-r30", Days: 30}, "r60": {Bucket: "c-r60", Days: 60}}
	s.Plans = map[string]placementtest.Plan{"chain": {
		Copies: []placementtest.Copy{
			{Name: "primary", Site: "region-a", Class: "r30", From: []string{placement.Capture}},
			{Name: "second", Site: "region-b", Class: "r30", From: []string{"primary"}},
			{Name: "third", Site: "region-c", Class: "r30", From: []string{"second", "primary"}},
		},
		Records: []placementtest.Record{{Site: "region-a", Class: "r730"}},
		Tiers:   []string{"t2"},
	}}
	return s
}

func chainStand(t *testing.T) *s3test.Server {
	t.Helper()
	srv := stand(t)
	srv.AddBucket("c-r30", "region-c", 30, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}})
	srv.AddBucket("c-r60", "region-c", 60, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}})
	return srv
}

// A source whose manifest cannot be read holds back nothing another source holds: the copy reads it from the next.
func TestAnUnreadableSourceManifestFallsBackToTheNextSource(t *testing.T) {
	srv := chainStand(t)
	backup(t, srv, "20261124t040000z", true)
	key, _ := ds.ObjectKey("20261124t040000z", repository.ManifestName)
	// the second copy is complete, but its manifest cannot be read there
	if _, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain())).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.Delete("c-r30", key)
	delete(srv.Buckets["c-r30"].Objects, key)
	srv.Refuse = func(method, bucket, k string) bool { return method == http.MethodGet && bucket == "b-r30" && k == key }
	c := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain()))
	res, err := c.Once(context.Background())
	if err != nil || res.Failed != 0 || srv.Object("c-r30", key) == nil {
		t.Fatalf("%+v %v", res, err)
	}
}
