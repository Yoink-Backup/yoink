package copier_test

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var snapshots = config.SnapshotRepository{Namespace: "logs", Name: "snapshots", Tier: "logs-snapshots", Prefix: "repo/", Latest: "index.latest"}

func snapshotStand(t *testing.T) *s3test.Server {
	t.Helper()
	srv := s3test.New(map[string]string{"engine": "e", "copier": "c", "restore": "x", "writer": "w"})
	t.Cleanup(srv.Close)
	pairBuckets(srv)
	srv.AddBucket("snaps", "region-a", 30, map[string][]string{"copier": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion}})
	// the copier reads its own data set's descriptions in the objects store, nothing in the points'
	srv.AddBucket("b-r30", "region-b", 30, map[string][]string{"copier": {s3test.Put, s3test.List}, "restore": {s3test.Get, s3test.List}})
	srv.AddBucket("b-r60", "region-b", 60, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}, "restore": {s3test.Get, s3test.List}})
	return srv
}

func snapshotCopier(t *testing.T, srv *s3test.Server, r copier.RecipientSource, now time.Time) *copier.Copier {
	srv.Now = func() time.Time { return now }
	p := config.Platform{Cluster: "lab", SnapshotRepositories: []config.SnapshotRepository{snapshots}}
	c := copierOf(srv, p, placementtest.Read(t, spec("snapshots")))
	c.Recipients, c.Now = r, func() time.Time { return now }
	return c
}

// points reads every point of the snapshot repository in the second region with the namespace's key: per run, each
// key's content as restored from its stored copy, and the copies' IDs
func points(t *testing.T, srv *s3test.Server, id *age.X25519Identity) (map[string]map[string]string, map[string]map[string]string) {
	t.Helper()
	ctx := context.Background()
	c := srv.Client("region-b", "restore")
	listed, _ := c.List(ctx, "b-r30", "")
	contents, ids := map[string]map[string]string{}, map[string]map[string]string{}
	ds := snapshots.DataSet("lab")
	for _, b := range repository.Catalog(listed)[ds] {
		data, _ := c.Get(ctx, "b-r30", b.Dir+repository.ManifestName, 1<<20)
		m, err := repository.ReadManifest(data)
		if err != nil || m.Kind != copier.SnapshotKind || m.Payload.Format != repository.BucketIndexFormat || len(m.References) != len(m.ReferencePartCounts) {
			t.Fatalf("manifest: %v %+v", err, m)
		}
		var plain bytes.Buffer
		if err := repository.Fetch(ctx, repository.BucketGetter(c.Bucket("b-r30"), b), m, &plain, id); err != nil {
			t.Fatal(err)
		}
		var index repository.BucketIndex
		if err := json.Unmarshal(plain.Bytes(), &index); err != nil {
			t.Fatal(err)
		}
		contents[b.Run], ids[b.Run] = map[string]string{}, map[string]string{}
		for _, o := range index.Objects {
			var body []byte
			for _, p := range o.Parts {
				sealed, err := c.Get(ctx, "b-r60", ds.Prefix()+p.Name, 64<<20)
				if err != nil || store.Checksum(sealed) != p.SHA256 {
					t.Fatalf("part %s: %v", p.Name, err)
				}
				opened, err := repository.Open(sealed, id)
				if err != nil {
					t.Fatal(err)
				}
				body = append(body, opened...)
			}
			contents[b.Run][o.Key], ids[b.Run][o.Key] = string(body), o.ID
		}
	}
	return contents, ids
}

func sortedRuns(m map[string]map[string]string) []string {
	var runs []string
	for r := range m {
		runs = append(runs, r)
	}
	sort.Strings(runs)
	return runs
}

func TestEachStateOfASnapshotRepositoryIsAPointThatStoresEachFileOncePerWindow(t *testing.T) {
	srv := snapshotStand(t)
	r := newRecipients()
	ctx := context.Background()
	day := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	srv.Store("snaps", "repo/a.dat", []byte("file a"), day, nil)
	srv.Store("snaps", "repo/b.dat", []byte("file b"), day, nil)
	srv.Store("snaps", "repo/index-1", []byte("gen 1"), day, nil)
	srv.Store("snaps", "repo/index.latest", []byte("1"), day.Add(time.Minute), nil)
	if _, err := snapshotCopier(t, srv, r, day.Add(time.Hour)).Once(ctx); err != nil {
		t.Fatal(err)
	}
	// the same state again: no new point
	if res, err := snapshotCopier(t, srv, r, day.Add(2*time.Hour)).Once(ctx); err != nil || res.Copied != 0 {
		t.Fatalf("an unchanged state copied %+v: %v", res, err)
	}
	// the next day's state: a deleted, c and generation 2 added
	next := day.AddDate(0, 0, 1)
	srv.Store("snaps", "repo/c.dat", []byte("file c"), next, nil)
	srv.Store("snaps", "repo/index-2", []byte("gen 2"), next, nil)
	srv.Store("snaps", "repo/index.latest", []byte("2"), next.Add(time.Minute), nil)
	srv.Delete("snaps", "repo/a.dat")
	if _, err := snapshotCopier(t, srv, r, next.Add(time.Hour)).Once(ctx); err != nil {
		t.Fatal(err)
	}
	// a month later the files still in use are stored again: their first copies' locks would end within the point's
	later := next.AddDate(0, 0, 31)
	srv.Store("snaps", "repo/index.latest", []byte("3"), later, nil)
	if _, err := snapshotCopier(t, srv, r, later.Add(time.Hour)).Once(ctx); err != nil {
		t.Fatal(err)
	}
	contents, ids := points(t, srv, r.ids["logs"])
	runs := sortedRuns(contents)
	if len(runs) != 3 {
		t.Fatalf("points %v", runs)
	}
	first, second, third := contents[runs[0]], contents[runs[1]], contents[runs[2]]
	if first["repo/a.dat"] != "file a" || first["repo/b.dat"] != "file b" || first["repo/index.latest"] != "1" || len(first) != 4 {
		t.Fatalf("first point %v", first)
	}
	if _, kept := second["repo/a.dat"]; kept || second["repo/c.dat"] != "file c" || second["repo/index.latest"] != "2" || len(second) != 5 {
		t.Fatalf("second point %v", second)
	}
	if ids[runs[1]]["repo/b.dat"] != ids[runs[0]]["repo/b.dat"] {
		t.Fatal("the next day's point stores an unchanged file again")
	}
	if third["repo/b.dat"] != "file b" || ids[runs[2]]["repo/b.dat"] == ids[runs[0]]["repo/b.dat"] {
		t.Fatal("a month later the point reuses a copy whose lock ends within its own")
	}
	if keys := srv.Keys("b-r60"); strings.Contains(strings.Join(keys, ","), "a.dat") || strings.Contains(strings.Join(keys, ","), "repo/") {
		t.Fatal("an object's name tells what it holds")
	}
}

func TestAPartialAttemptLeavesItsIDAndTheNextTakesAnother(t *testing.T) {
	srv := snapshotStand(t)
	r := newRecipients()
	day := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	srv.Store("snaps", "repo/index.latest", []byte("1"), day, nil)
	c := snapshotCopier(t, srv, r, day.Add(time.Hour))
	// a failed run left a part of the file's first copy, without its description
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, k := range srv.Keys("b-r30") {
		srv.Buckets["b-r30"].Objects[k].DeleteMarker = true // the point of that run is gone from the listing
	}
	for _, k := range srv.Keys("b-r60") {
		if strings.HasSuffix(k, "/object.json") {
			srv.Buckets["b-r60"].Objects[k].DeleteMarker = true
		}
	}
	if _, err := snapshotCopier(t, srv, r, day.Add(2*time.Hour)).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	contents, _ := points(t, srv, r.ids["logs"])
	if len(contents) != 1 {
		t.Fatalf("points %v", contents)
	}
	for _, c := range contents {
		if c["repo/index.latest"] != "1" {
			t.Fatalf("point %v", c)
		}
	}
}

func TestAStateWrittenJustBeforeAPointsRunIsCopiedByTheNextRun(t *testing.T) {
	srv := snapshotStand(t)
	r := newRecipients()
	run := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	srv.Store("snaps", "repo/index.latest", []byte("1"), run.Add(-time.Hour), nil)
	if _, err := snapshotCopier(t, srv, r, run).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	// the engine wrote its next state while that run went on, before the run's time as the copier's clock took it: the
	// run may have listed the earlier state
	srv.Store("snaps", "repo/index.latest", []byte("2"), run.Add(-2*time.Minute), nil)
	if _, err := snapshotCopier(t, srv, r, run.Add(15*time.Minute)).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	contents, _ := points(t, srv, r.ids["logs"])
	runs := sortedRuns(contents)
	if len(runs) != 2 || contents[runs[1]]["repo/index.latest"] != "2" {
		t.Fatalf("points %v", contents)
	}
}

// A file larger than a part is read part by part, a ranged request of its own per part, so a large file does not
// depend on one request outliving the client's timeout; its point restores it whole.
func TestALargeFileIsReadPartByPart(t *testing.T) {
	srv := snapshotStand(t)
	r := newRecipients()
	day := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	large := bytes.Repeat([]byte("snapshot"), (2*repository.PartSize+5)/8+1)
	srv.Store("snaps", "repo/big.dat", large, day, nil)
	srv.Store("snaps", "repo/index.latest", []byte("1"), day.Add(time.Minute), nil)
	if _, err := snapshotCopier(t, srv, r, day.Add(time.Hour)).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if srv.RangedGets < 3 {
		t.Fatalf("%d ranged reads for a file of three parts", srv.RangedGets)
	}
	contents, _ := points(t, srv, r.ids["logs"])
	for _, run := range sortedRuns(contents) {
		if contents[run]["repo/big.dat"] != string(large) {
			t.Fatal("the large file was not stored whole")
		}
	}
}
