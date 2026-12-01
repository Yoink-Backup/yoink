package reader_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// chunked is the manifest of a point that captured 5000 bytes beside its 96-byte index.
func chunked(t *testing.T) []byte {
	t.Helper()
	m, err := repository.ReadManifest(manifest(t))
	if err != nil {
		t.Fatal(err)
	}
	m.Payload.Size, m.Checks = 96, map[string]string{"chunkBytes": "5000"}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The reader serves what each repository holds of a data set, per site and repository: every object of the data set
// as stored, and what its newest complete point captured where the repository holds points. No series names a point.
func TestTheReaderServesStoredAndLogicalBytesPerSiteAndRepository(t *testing.T) {
	srv, r, reg := setup(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	written := now.Add(-8 * time.Hour)
	m := chunked(t)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", m, written.Add(time.Minute), nil)
	}
	srv.Store("a-r60", "steel/web-app/web-app-postgresql/objects/x/00000.age", make([]byte, 700), written, nil)
	srv.Store("a-r730", "steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t050000z.json", make([]byte, 11), written, nil)
	srv.Store("a-r30", "steel/other/db/backups/2026/11/24/20261124t040000z/data/00000.age", make([]byte, 9), written, nil) // a run without its manifest yet
	r.Poll(context.Background())
	out := series(reg)
	points := 3 + len(m)
	for _, want := range []string{
		`yoink_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r30"} ` + itoa(int64(points)),
		`yoink_stored_bytes{dataset="web-app/web-app-postgresql",location="region-b",repository="b-r30"} ` + itoa(int64(points)),
		`yoink_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"} 700`,
		`yoink_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r730"} 11`,
		`yoink_stored_bytes{dataset="other/db",location="region-a",repository="a-r30"} 9`,
		`yoink_logical_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r30"} 5096`,
		`yoink_logical_bytes{dataset="web-app/web-app-postgresql",location="region-b",repository="b-r30"} 5096`,
		`yoink_stored_bytes_measured_timestamp_seconds{location="region-a",repository="a-r60"} ` + itoa(now.Unix()),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s in\n%s", want, out)
		}
	}
	for _, not := range []string{`yoink_logical_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"}`, `yoink_logical_bytes{dataset="other/db"`, "20261124t040000z"} {
		if strings.Contains(out, not) {
			t.Fatalf("%s in\n%s", not, out)
		}
	}
	sizes := r.Findings().DataSets["web-app/web-app-postgresql"]["region-a"].Sizes
	if len(sizes) != 3 || sizes[0].Repository != "a-r30" || sizes[0].StoredBytes != int64(points) || sizes[0].LogicalBytes != 5096 ||
		sizes[1].Repository != "a-r60" || sizes[1].StoredBytes != 700 || !sizes[1].Measured.Equal(now) {
		t.Fatalf("%+v", sizes)
	}
}

// A repository that cannot be listed keeps the sizes of its last listing and that listing's time, so the series do
// not drop to nothing and an alert on the time sees that nothing measures them.
func TestAnUnlistedRepositoryKeepsItsSizesAndItsMeasuredTime(t *testing.T) {
	srv, r, reg := setup(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	srv.Store("a-r60", "steel/web-app/web-app-postgresql/objects/x/00000.age", make([]byte, 700), now.Add(-time.Hour), nil)
	r.Poll(context.Background())
	first := now
	srv.AddBucket("a-r60", "region-a", 60, map[string][]string{"reader": {s3test.Get}}) // the listing is now refused
	now = now.Add(time.Hour)
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"} 700`,
		`yoink_stored_bytes_measured_timestamp_seconds{location="region-a",repository="a-r60"} ` + itoa(first.Unix()),
		`yoink_stored_bytes_measured_timestamp_seconds{location="region-a",repository="a-r30"} ` + itoa(now.Unix()),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s in\n%s", want, out)
		}
	}
}

// The projection is the size at the repository's steady state. A data set whose oldest object has reached the lock's
// end holds what it will keep holding. A younger one grows at its recent rate until then: its first day's writes are
// its first full copy and count as no growth.
func TestTheProjectionAddsRecentGrowthUntilTheLockExpires(t *testing.T) {
	srv, r, reg := setup(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	day := 24 * time.Hour
	object := func(ds, id string, size int, age time.Duration) {
		srv.Store("a-r60", "steel/shop/"+ds+"/objects/"+id+"/00000.age", make([]byte, size), now.Add(-age), nil)
	}
	// young: a first full copy 10 days ago, then 100 bytes a day; 60 days of lock leave 50 to grow
	object("young", "base", 10000, 10*day)
	for d := range 7 {
		object("young", "delta-"+itoa(int64(d)), 100, time.Duration(d)*day+time.Hour)
	}
	// settled: its oldest object is as old as the lock, so what is written replaces what expires
	object("settled", "old", 5000, 60*day)
	object("settled", "new", 300, time.Hour)
	// fresh: only its first day, which says nothing about growth
	object("fresh", "base", 800, 2*time.Hour)
	// starting: three days old, so two days of growth after its first: 50 bytes a day
	object("starting", "base", 1000, 3*day)
	object("starting", "delta", 100, time.Hour)
	r.Poll(context.Background())
	out := series(reg)
	for ds, want := range map[string]int64{"young": 10700 + 100*50, "settled": 5300, "fresh": 800, "starting": 1100 + 50*57} {
		line := `yoink_projected_stored_bytes{dataset="shop/` + ds + `",location="region-a",repository="a-r60"} ` + itoa(want)
		if !strings.Contains(out, line) {
			t.Fatalf("no %s in\n%s", line, out)
		}
	}
}

// referencing is the manifest of the data set's newest point, which references the stored objects of the IDs.
func referencing(t *testing.T, ids ...string) []byte {
	t.Helper()
	m, err := repository.ReadManifest(manifest(t))
	if err != nil {
		t.Fatal(err)
	}
	m.References, m.ReferencePartCounts = ids, make([]int, len(ids))
	for i := range ids {
		m.ReferencePartCounts[i] = 1
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// An objects repository stores unchanged data again once per reuse window, so what the newest point references lies
// there twice once the first round has come (60 days of lock, 30 of reuse). A data set younger than the reuse window
// holds it once: its projection adds the round still to come to its growth.
func TestTheProjectionOfAYoungDataSetAddsTheRoundThatStoresItsDataAgain(t *testing.T) {
	srv, r, reg := setup(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	day := 24 * time.Hour
	object := func(id string, size int, age time.Duration) {
		srv.Store("a-r60", "steel/web-app/web-app-postgresql/objects/"+id+"/00000.age", make([]byte, size), now.Add(-age), nil)
	}
	ids := []string{repository.NewObjectID()}
	object(ids[0], 10000, 10*day)
	for d := range 7 {
		id := repository.NewObjectID()
		object(id, 100, time.Duration(d)*day+time.Hour)
		ids = append(ids, id)
	}
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now.Add(-time.Hour), nil)
	srv.Store("a-r30", dir+"manifest.json", referencing(t, ids...), now.Add(-time.Hour), nil)
	r.Poll(context.Background())
	// 10700 stored, 100 a day for the 50 days left, and the 10700 the newest point references once more
	want := `yoink_projected_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"} ` + itoa(10700+100*50+10700)
	if out := series(reg); !strings.Contains(out, want) {
		t.Fatalf("no %s in\n%s", want, out)
	}
}

// After a round the recent writes may be the round itself, which is no growth: the rate then comes from the data
// set's whole life less the rounds it has stored, and no further round is added, since the data lies there twice.
func TestTheProjectionAfterARoundCountsItAsNoGrowth(t *testing.T) {
	srv, r, reg := setup(t)
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	day := 24 * time.Hour
	object := func(id string, size int, age time.Duration) {
		srv.Store("a-r60", "steel/web-app/web-app-postgresql/objects/"+id+"/00000.age", make([]byte, size), now.Add(-age), nil)
	}
	again := repository.NewObjectID()
	object(repository.NewObjectID(), 10000, 40*day)
	object(again, 10000, 3*day) // the round: within the recent window
	for d := range 39 {
		object(repository.NewObjectID(), 100, time.Duration(d)*day+time.Hour)
	}
	srv.Store("a-r30", dir+"data/00000.age", []byte("age"), now.Add(-time.Hour), nil)
	srv.Store("a-r30", dir+"manifest.json", referencing(t, again), now.Add(-time.Hour), nil)
	r.Poll(context.Background())
	// 23900 stored; 13900 written after the first day, less one round of 10000, in 39 days: 100 a day for 20 days
	want := `yoink_projected_stored_bytes{dataset="web-app/web-app-postgresql",location="region-a",repository="a-r60"} ` + itoa(23900+100*20)
	if out := series(reg); !strings.Contains(out, want) {
		t.Fatalf("no %s in\n%s", want, out)
	}
}
