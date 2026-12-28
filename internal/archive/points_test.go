package archive_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

func byName(points []archive.RecoveryPoint) map[string]archive.RecoveryPoint {
	out := map[string]archive.RecoveryPoint{}
	for _, p := range points {
		out[p.Name] = p
	}
	return out
}

// A namespace's points are what its prefix in both repositories holds: one per data set and run, with a copy per
// repository that lists its manifest and that copy's state as the age reader judges it, the manifest's facts, the
// registration from its catalog, the Backup that made it, and whether its DataSet exists now. A list carries no files.
func TestANamespacesPointsComeFromBothRepositories(t *testing.T) {
	points, srv, exist := archivetest.Points(t)
	exist["shop/orders"] = "uid-now"
	files := []archive.PointFile{{Path: "/point/dump", Bytes: 4096, SHA256: "sha256:" + strings.Repeat("ab", 32)}}
	both := archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure", DataSetUID: "uid-then", Backup: "orders-x7", Files: files}
	id := archivetest.Seed(t, srv, archivetest.PointsA, both)
	if again := archivetest.Seed(t, srv, archivetest.PointsB, both); again != id {
		t.Fatal("the copier copies the manifest as it is")
	}
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261128t040000z", Kind: "procedure", DataSetUID: "uid-now", Backup: "orders-y8"})
	gone := archivetest.Point{Namespace: "shop", DataSet: "pg.legacy", Run: "20261101t000000z", Kind: "postgres"}
	archivetest.Seed(t, srv, archivetest.PointsA, gone)
	archivetest.Seed(t, srv, archivetest.PointsB, gone)
	srv.Delete(archivetest.PointsB, "lab/shop/pg.legacy/backups/2026/11/01/20261101t000000z/data/00000.age")
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "web", DataSet: "sessions", Run: "20261127t040000z", Kind: "postgres"})
	var partsRead int
	var mu sync.Mutex
	srv.Refuse = func(_, _, key string) bool {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(key, "/data/") {
			partsRead++
		}
		return false
	}

	list, err := points.List(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	got := byName(list)
	if len(got) != 3 {
		t.Fatalf("shop's points: %v", got)
	}
	p := got["orders.20261127t040000z"]
	s := p.Spec
	if p.Namespace != "shop" || p.Labels[archive.LabelDataSet] != "orders" || p.Labels[archive.LabelKind] != "procedure" ||
		s.ID != id || s.Run != "20261127t040000z" || s.Kind != "procedure" || s.Tier != "T1" || s.Program != "v0.24.0" ||
		s.Size != 4096 || s.Digest != "sha256:"+strings.Repeat("00", 32) ||
		s.Started == nil || s.Finished == nil || !s.Finished.Time.Equal(s.Started.Add(90*time.Second)) || !p.CreationTimestamp.Time.Equal(s.Finished.Time) {
		t.Fatalf("the manifest's facts: %+v", p)
	}
	if s.DataSet != (archive.PointDataSet{Name: "orders", Exists: true, UID: "uid-now"}) {
		t.Fatalf("the DataSet as it is now: %+v", s.DataSet)
	}
	if s.Registration == nil || *s.Registration != (archive.PointRegistration{DataSetUID: "uid-then",
		Subject: archive.PointSubject{APIVersion: "stores.example.com/v1", Kind: "Store", Name: "orders"}}) {
		t.Fatalf("the registration from the catalog: %+v", s.Registration)
	}
	if s.MadeBy == nil || *s.MadeBy != (archive.PointMaker{Kind: "Backup", Name: "orders-x7"}) {
		t.Fatalf("made by: %+v", s.MadeBy)
	}
	if len(s.Copies) != 2 || s.Copies[0].Site != "region-a" || s.Copies[0].Bucket != archivetest.PointsA || s.Copies[1].Site != "region-b" ||
		s.Copies[0].State != repository.CopyVisible || s.Copies[1].State != repository.CopyVisible ||
		s.Copies[0].LockedUntil == nil || !s.Copies[0].LockedUntil.Time.After(s.Finished.AddDate(0, 0, 29)) {
		t.Fatalf("both copies, locked: %+v", s.Copies)
	}
	if p.Files != nil {
		t.Fatal("a list carries no files")
	}
	if one := got["orders.20261128t040000z"].Spec.Copies; len(one) != 1 || one[0].Site != "region-a" {
		t.Fatalf("a point not copied yet has one copy: %+v", one)
	}
	legacy := got["pg.legacy.20261101t000000z"]
	if legacy.Spec.DataSet.Exists || legacy.Spec.DataSet.Name != "pg.legacy" || legacy.Spec.Registration != nil || legacy.Spec.MadeBy != nil ||
		len(legacy.Spec.Copies) != 2 || legacy.Spec.Copies[0].State != repository.CopyVisible || legacy.Spec.Copies[1].State != repository.CopyMissingParts {
		t.Fatalf("a point whose DataSet is gone, a copy without its part: %+v", legacy.Spec)
	}
	if partsRead != 0 {
		t.Fatalf("a part was read %d times; parts are only listed", partsRead)
	}
	all, err := points.List(context.Background(), "")
	if err != nil || len(all) != 4 || all[3].Namespace != "web" {
		t.Fatalf("every namespace's points: %+v %v", all, err)
	}
}

// A get reads one point with its file list; a point that no repository holds, or a name of another shape, is not found.
func TestAGetReadsOnePointWithItsFiles(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	files := []archive.PointFile{{Path: "/point/dump", Bytes: 4096, SHA256: "sha256:" + strings.Repeat("ab", 32)}}
	archivetest.Seed(t, srv, archivetest.PointsB, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure", DataSetUID: "u", Backup: "b", Files: files})
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261128t040000z", Kind: "procedure", DataSetUID: "u", Backup: "c"})
	p, err := points.Get(context.Background(), "shop", "orders.20261127t040000z")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "orders.20261127t040000z" || len(p.Files) != 1 || p.Files[0] != files[0] || p.Spec.DataSet.Exists ||
		len(p.Spec.Copies) != 1 || p.Spec.Copies[0].Site != "region-b" {
		t.Fatalf("get: %+v", p)
	}
	for _, name := range []string{"orders.20261126t040000z", "orders", "orders.x", "Orders.20261127t040000z"} {
		if _, err := points.Get(context.Background(), "shop", name); !errors.Is(err, archive.ErrPointNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := points.Get(context.Background(), "web", "orders.20261127t040000z"); !errors.Is(err, archive.ErrPointNotFound) {
		t.Fatalf("another namespace: %v", err)
	}
}

// A copy whose manifest cannot be read is Unverified and its lock unknown, as the age reader judges such a copy; the
// point keeps the facts of the copy that could be read.
func TestACopyWhoseManifestCannotBeReadIsUnverified(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	p := archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "postgres"}
	id := archivetest.Seed(t, srv, archivetest.PointsA, p)
	archivetest.Seed(t, srv, archivetest.PointsB, p)
	srv.Refuse = func(_, bucket, key string) bool {
		return bucket == archivetest.PointsB && strings.HasSuffix(key, repository.ManifestName)
	}
	list, err := points.List(context.Background(), "shop")
	if err != nil || len(list) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	s := list[0].Spec
	if s.ID != id || s.Copies[0].State != repository.CopyVisible || s.Copies[1].State != repository.CopyUnverified || s.Copies[1].LockedUntil != nil {
		t.Fatalf("%+v", s)
	}
}

// A repository that cannot be listed fails the request: a list without it would show its copies missing.
func TestARepositoryThatCannotBeListedFailsTheList(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "postgres"})
	srv.Refuse = func(method, bucket, key string) bool {
		return bucket == archivetest.PointsB && key == "" && method == http.MethodGet
	}
	if _, err := points.List(context.Background(), "shop"); err == nil {
		t.Fatal("a list without the remote repository")
	}
}

// A caller who gives up, as a request that timed out does, leaves the scan to go on: the next one gets its listing,
// complete, without the repositories being read again.
func TestAScanOutlivesTheCallerWhoStartedIt(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	id := archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "postgres"})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	var once sync.Once
	var listings atomic.Int32
	srv.Refuse = func(method, bucket, key string) bool {
		if method == http.MethodGet && key == "" {
			listings.Add(1)
		}
		if strings.HasSuffix(key, repository.ManifestName) {
			once.Do(func() {
				cancel()
				<-release
			})
		}
		return false
	}
	if _, err := points.List(ctx, "shop"); !errors.Is(err, context.Canceled) {
		t.Errorf("the caller who left got %v", err)
	}
	close(release)
	list, err := points.List(t.Context(), "shop")
	if err != nil || len(list) != 1 || list[0].Spec.ID != id || list[0].Spec.Copies[0].State != repository.CopyVisible || list[0].Spec.Copies[0].LockedUntil == nil {
		t.Fatalf("next listing: %+v, %v", list, err)
	}
	if got := listings.Load(); got != 2 {
		t.Errorf("%d listings of the two repositories, not one each", got)
	}
}

// A namespace's listing is kept 60 s, so the console's polls do not read the repositories each time; whether a DataSet
// exists is asked at every request.
func TestANamespacesListingIsKeptAMinute(t *testing.T) {
	points, srv, exist := archivetest.Points(t)
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	points.Now = func() time.Time { return now }
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "postgres"})
	if list, err := points.List(context.Background(), "shop"); err != nil || len(list) != 1 || list[0].Spec.DataSet.Exists {
		t.Fatalf("%+v %v", list, err)
	}
	var mu sync.Mutex
	requests := 0
	srv.Refuse = func(string, string, string) bool {
		mu.Lock()
		defer mu.Unlock()
		requests++
		return false
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return requests
	}
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261128t040000z", Kind: "postgres"})
	exist["shop/orders"] = "uid"
	now = now.Add(59 * time.Second)
	list, err := points.List(context.Background(), "shop")
	if err != nil || len(list) != 1 || !list[0].Spec.DataSet.Exists || count() != 0 {
		t.Fatalf("within the minute: %+v %v, %d requests", list, err, count())
	}
	list[0].Spec.Copies[0].State = "changed by a caller"
	if list, _ := points.List(context.Background(), "shop"); list[0].Spec.Copies[0].State != repository.CopyVisible {
		t.Fatal("a caller changed the kept listing")
	}
	now = now.Add(2 * time.Second)
	list, err = points.List(context.Background(), "shop")
	if err != nil || len(list) != 2 {
		t.Fatalf("after the minute: %+v %v", list, err)
	}
}

// A point that references stored objects is Visible in a region only once the region's objects repository holds every
// part of them; a region whose objects repository yoink-api does not know leaves the copy Unverified.
func TestACopyThatReferencesObjectsCountsTheObjectsRepository(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	srv.AddBucket("objects-a", "region-a", 60, map[string][]string{archivetest.CatalogKey: {s3test.Get, s3test.List}})
	points.Repositories[0].Objects = "objects-a"
	now := time.Now()
	points.Now = func() time.Time { return now }
	p := archivetest.Point{Namespace: "gitlab", DataSet: "lfs", Run: "20261127t040000z", Kind: "bucket"}
	archivetest.Seed(t, srv, archivetest.PointsA, p)
	archivetest.Seed(t, srv, archivetest.PointsB, p)
	d := repository.DataSet{Cluster: archivetest.Cluster, Namespace: "gitlab", Name: "lfs"}
	id := repository.NewObjectID()
	setReference := func(bucket, run string, counts []int) {
		t.Helper()
		dir, _ := d.BackupDir(run)
		o := srv.Object(bucket, dir+repository.ManifestName)
		m, err := repository.ReadManifest(o.Body)
		if err != nil {
			t.Fatal(err)
		}
		m.References, m.ReferencePartCounts = []string{id}, counts
		body, _ := json.Marshal(m)
		srv.Store(bucket, dir+repository.ManifestName, body, o.LastModified, nil)
	}
	for _, bucket := range []string{archivetest.PointsA, archivetest.PointsB} {
		setReference(bucket, p.Run, []int{1})
	}
	states := func() []string {
		t.Helper()
		list, err := points.List(context.Background(), "gitlab")
		if err != nil || len(list) != 1 {
			t.Fatalf("%+v %v", list, err)
		}
		return []string{list[0].Spec.Copies[0].State, list[0].Spec.Copies[1].State}
	}
	if got := states(); got[0] != repository.CopyMissingParts || got[1] != repository.CopyUnverified {
		t.Fatalf("without the object: %v", got)
	}
	key, _ := d.ObjectPartKey(repository.ObjectPartName(id, 0))
	srv.Store("objects-a", key, []byte("sealed object"), time.Now(), nil)
	now = now.Add(archive.PointsTTL) // past the kept listing
	if got := states(); got[0] != repository.CopyVisible || got[1] != repository.CopyUnverified {
		t.Fatalf("with the object: %v", got)
	}
	// Two older points share the part count recorded by the newer point in this site's listing.
	for _, run := range []string{"20261125t040000z", "20261126t040000z"} {
		p.Run = run
		archivetest.Seed(t, srv, archivetest.PointsA, p)
		setReference(archivetest.PointsA, run, nil)
	}
	now = now.Add(archive.PointsTTL)
	list, err := points.List(t.Context(), "gitlab")
	if err != nil || len(list) != 3 {
		t.Fatalf("listing with older manifests: %d points, %v", len(list), err)
	}
	for _, point := range list {
		if got := point.Spec.Copies[0].State; got != repository.CopyVisible {
			t.Errorf("%s: got %s, want visible", point.Spec.Run, got)
		}
	}

}

// A point's index archive is small: its data lies in the chunks it references, whose bytes
// (as captured, the ones it reuses included) it shows beside the index's, so a point never looks empty.
func TestAPointShowsItsDataBytesBesideItsIndex(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure",
		DataSetUID: "u", Backup: "b", Checks: map[string]string{"chunkBytes": "2000000000"}})
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261128t040000z", Kind: "procedure", DataSetUID: "u", Backup: "c"})
	p, err := points.Get(context.Background(), "shop", "orders.20261127t040000z")
	if err != nil {
		t.Fatal(err)
	}
	if p.Spec.Size != 4096 || p.Spec.DataBytes != 2000000000 {
		t.Fatalf("index %d, data %d", p.Spec.Size, p.Spec.DataBytes)
	}
	if old, _ := points.Get(context.Background(), "shop", "orders.20261128t040000z"); old.Spec.DataBytes != 0 {
		t.Fatalf("a point that records no data bytes shows none: %d", old.Spec.DataBytes)
	}
}

func TestAPointRetainsItsDataCountWhenTheLogicalTotalSaturates(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure",
		Checks: map[string]string{"chunkBytes": "9223372036854775806"}})
	p, err := points.Get(t.Context(), "shop", "orders.20261127t040000z")
	if err != nil {
		t.Fatal(err)
	}
	if p.Spec.DataBytes != math.MaxInt64-1 || p.Spec.LogicalBytes != math.MaxInt64 {
		t.Fatalf("data %d, logical %d", p.Spec.DataBytes, p.Spec.LogicalBytes)
	}
}

// Each copy says what its site holds for the point: its own objects, the objects it references in full, and the part
// only it needs. Two points that share a chunk both count it as stored and neither as unique; a copy whose site's
// objects repository is not listed has no size, and the point's total is the sum of the copies that have one.
func TestACopyShowsItsStoredAndUniqueBytes(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	srv.AddBucket("objects-a", "region-a", 60, map[string][]string{archivetest.CatalogKey: {s3test.Get, s3test.List}})
	points.Repositories[0].Objects = "objects-a"
	d := repository.DataSet{Cluster: archivetest.Cluster, Namespace: "shop", Name: "orders"}
	reference := func(bucket, run string, ids ...string) {
		t.Helper()
		dir, _ := d.BackupDir(run)
		o := srv.Object(bucket, dir+repository.ManifestName)
		m, err := repository.ReadManifest(o.Body)
		if err != nil {
			t.Fatal(err)
		}
		m.References, m.ReferencePartCounts = ids, make([]int, len(ids))
		for i := range ids {
			m.ReferencePartCounts[i] = 1
		}
		body, _ := json.Marshal(m)
		srv.Store(bucket, dir+repository.ManifestName, body, o.LastModified, nil)
	}
	object := func(id string, size int) {
		key, _ := d.ObjectPartKey(repository.ObjectPartName(id, 0))
		srv.Store("objects-a", key, make([]byte, size), time.Now(), nil)
	}
	first := archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "procedure", DataSetUID: "u", Backup: "a",
		Checks: map[string]string{"chunkBytes": "5000"}}
	second := archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261128t040000z", Kind: "procedure", DataSetUID: "u", Backup: "b"}
	archivetest.Seed(t, srv, archivetest.PointsA, first)
	archivetest.Seed(t, srv, archivetest.PointsB, first)
	archivetest.Seed(t, srv, archivetest.PointsA, second)
	base, delta1, delta2 := repository.NewObjectID(), repository.NewObjectID(), repository.NewObjectID()
	object(base, 1000)
	object(delta1, 40)
	object(delta2, 60)
	reference(archivetest.PointsA, first.Run, base, delta1)
	reference(archivetest.PointsB, first.Run, base, delta1)
	reference(archivetest.PointsA, second.Run, base, delta2)

	list, err := points.List(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	got := byName(list)["orders."+first.Run].Spec
	a, b := got.Copies[0], got.Copies[1]
	if a.Size == nil || a.Size.ReferencedBytes != 1040 || a.Size.UniqueBytes == nil || *a.Size.UniqueBytes != a.Size.OwnBytes+40 ||
		a.Size.StoredBytes != a.Size.OwnBytes+1040 || a.Size.OwnBytes == 0 {
		t.Fatalf("region-a: %+v", a.Size)
	}
	if b.Size != nil {
		t.Fatalf("region-b has no objects repository listed, so no size: %+v", b.Size)
	}
	if got.StoredBytes != a.Size.StoredBytes || got.LogicalBytes != 4096+5000 {
		t.Fatalf("stored %d, logical %d", got.StoredBytes, got.LogicalBytes)
	}
	// a get of one point still counts the data set's other points' references
	one, err := points.Get(context.Background(), "shop", "orders."+second.Run)
	if err != nil {
		t.Fatal(err)
	}
	if size := one.Spec.Copies[0].Size; size == nil || size.ReferencedBytes != 1060 || *size.UniqueBytes != size.OwnBytes+60 {
		t.Fatalf("a get: %+v", size)
	}
}

// A manifest that cannot be read may reference any object: no copy of its data set at that site claims unique bytes,
// though each keeps what it stores and references. Its own copy is Unverified without a size, and its point takes its
// facts from the site where the manifest can be read.
func TestAnUnreadManifestLeavesItsSitesUniqueBytesUnknown(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	d := repository.DataSet{Cluster: archivetest.Cluster, Namespace: "shop", Name: "orders"}
	id := repository.NewObjectID()
	key, _ := d.ObjectPartKey(repository.ObjectPartName(id, 0))
	for i, site := range []struct{ points, objects, region string }{{archivetest.PointsA, "objects-a", "region-a"}, {archivetest.PointsB, "objects-b", "region-b"}} {
		srv.AddBucket(site.objects, site.region, 60, map[string][]string{archivetest.CatalogKey: {s3test.Get, s3test.List}})
		points.Repositories[i].Objects = site.objects
		srv.Store(site.objects, key, make([]byte, 1000), time.Now(), nil)
	}
	readable, damaged := "20261127t040000z", "20261128t040000z"
	ids := map[string]string{}
	for _, bucket := range []string{archivetest.PointsA, archivetest.PointsB} {
		for _, run := range []string{readable, damaged} {
			archivetest.Seed(t, srv, bucket, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: run, Kind: "bucket"})
			dir, _ := d.BackupDir(run)
			o := srv.Object(bucket, dir+repository.ManifestName)
			m, err := repository.ReadManifest(o.Body)
			if err != nil {
				t.Fatal(err)
			}
			m.References, m.ReferencePartCounts = []string{id}, []int{1}
			body, _ := json.Marshal(m)
			ids[run] = repository.PointID(body)
			if bucket == archivetest.PointsA && run == damaged {
				body = body[:len(body)/2]
			}
			srv.Store(bucket, dir+repository.ManifestName, body, o.LastModified, nil)
		}
	}
	list, err := points.List(t.Context(), "shop")
	if err != nil || len(list) != 2 {
		t.Fatalf("%+v %v", list, err)
	}
	got := byName(list)
	first := got["orders."+readable].Spec.Copies
	if size := first[0].Size; size == nil || size.ReferencedBytes != 1000 || size.StoredBytes != size.OwnBytes+1000 || size.UniqueBytes != nil {
		t.Errorf("the readable copy beside the damaged one: %+v", size)
	}
	if size := first[1].Size; size == nil || size.UniqueBytes == nil || *size.UniqueBytes != size.OwnBytes {
		t.Errorf("the other site read every manifest: %+v", size)
	}
	second := got["orders."+damaged].Spec
	if second.Copies[0].State != repository.CopyUnverified || second.Copies[0].Size != nil || second.Copies[1].State != repository.CopyVisible {
		t.Errorf("the damaged copy: %+v", second.Copies)
	}
	if second.ID != ids[damaged] || second.Kind != "bucket" || second.Finished == nil {
		t.Errorf("facts from the site that can be read: %+v", second)
	}
}

// logged hands on each line a logger writes.
type logged chan string

func (l logged) Write(line []byte) (int, error) {
	l <- string(line)
	return len(line), nil
}

// A scan that fails after every caller has gone is seen in the log, once and without an object's key, and the next list
// reads anew.
func TestAScanThatFailsUnseenIsLoggedAndReadAgain(t *testing.T) {
	points, srv, _ := archivetest.Points(t)
	archivetest.Seed(t, srv, archivetest.PointsA, archivetest.Point{Namespace: "shop", DataSet: "orders", Run: "20261127t040000z", Kind: "postgres"})
	lines := make(logged, 10)
	points.Log = slog.New(slog.NewTextHandler(lines, nil))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	var once sync.Once
	var failing atomic.Bool
	failing.Store(true)
	srv.Refuse = func(method, _, key string) bool {
		if method != http.MethodGet || key != "" || !failing.Load() {
			return false
		}
		once.Do(func() {
			cancel()
			<-release
		})
		return true
	}
	if _, err := points.List(ctx, "shop"); !errors.Is(err, context.Canceled) {
		t.Errorf("the caller who left got %v", err)
	}
	close(release)
	var line string
	select {
	case line = <-lines:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing logged")
	}
	for _, want := range []string{"level=ERROR", "namespace=shop", "duration=", "403"} {
		if !strings.Contains(line, want) {
			t.Errorf("the line %q lacks %s", line, want)
		}
	}
	if strings.Contains(line, "orders") || strings.Contains(line, "http") {
		t.Errorf("the line names an object: %q", line)
	}
	failing.Store(false)
	list, err := points.List(t.Context(), "shop")
	if err != nil || len(list) != 1 {
		t.Fatalf("next listing: %+v, %v", list, err)
	}
	if len(lines) != 0 {
		t.Errorf("logged more: %q", <-lines)
	}
}
