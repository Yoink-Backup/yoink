package reader_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var (
	archive   = config.ArchiveBucket{Namespace: "logs", Name: "archive", Tier: "logs", SourceSite: "logs", Prefix: "events/"}
	snapshots = config.SnapshotRepository{Namespace: "search", Name: "snapshots", Tier: "search", SourceSite: "logs", Prefix: "repo/", Latest: "index.latest"}
)

// sourcesSpec is the two-site placement with the archive bucket's plan logs (its bucket archive at region-a, copied to
// b-r397 at region-b) and the snapshot repository's plan search (its bucket snaps at region-a, copied into region-b's
// points).
func sourcesSpec() placementtest.Spec {
	return placementtest.Pair().
		Source("logs", placementtest.Store{Bucket: "archive", Days: 397}, "r397", placementtest.Store{Bucket: "b-r397", Days: 397}).
		Source("search", placementtest.Store{Bucket: "snaps", Days: 30}, "r30", placementtest.Store{})
}

// archiveReader is a reader of a cluster with an archive bucket and a snapshot repository, whose buckets only the key
// of their own site reads (the source key, "source")
func archiveReader(t *testing.T, now time.Time) (*s3test.Server, *reader.Reader, *metrics.Registry) {
	t.Helper()
	srv := s3test.New(map[string]string{"reader": "r", "source": "s"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	read := map[string][]string{"reader": {s3test.Get, s3test.List, s3test.GetVersion, s3test.ListVersions}}
	for site, prefix := range map[string]string{"region-a": "a", "region-b": "b"} {
		for class, days := range map[string]int{"r30": 30, "r60": 60, "r730": 730} {
			srv.AddBucket(prefix+"-"+class, site, days, read)
		}
	}
	srv.AddBucket("archive", "region-a", 397, map[string][]string{"source": {s3test.Get, s3test.List, s3test.GetVersion, s3test.ListVersions}})
	srv.AddBucket("snaps", "region-a", 30, map[string][]string{"source": {s3test.List, s3test.ListVersions}})
	srv.AddBucket("b-r397", "region-b", 397, read)
	p := config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60",
		ArchiveBuckets: []config.ArchiveBucket{archive}, SnapshotRepositories: []config.SnapshotRepository{snapshots}}
	l, err := reader.Locations(p, placementtest.Read(t, sourcesSpec()), func(site string, st placement.Store) (store.Store, error) {
		if st.Bucket == "archive" || st.Bucket == "snaps" {
			if site != "logs" {
				t.Errorf("the source is read with the key of site %q", site)
			}
			return srv.Client(st.Region, "source").Bucket(st.Bucket), nil
		}
		return srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &reader.Reader{
		Platform: p, Tolerance: 15 * time.Minute, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Locations: l,
	}
	reg := &metrics.Registry{}
	r.Register(reg)
	return srv, r, reg
}

func TestAnArchiveBucketIsMeasuredInItsOwnBucketAndInItsCopy(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, r, reg := archiveReader(t, now)
	r.Placement = placementtest.Read(t, sourcesSpec())
	a := r.Platform.ArchiveBuckets[0]
	// the shipper's newest object arrived 2 minutes ago; one of yesterday's carries a lock an hour short
	newest := now.Add(-2 * time.Minute)
	srv.Store("archive", "events/source=inner/2026/11/28/b.log.gz", []byte("b"), newest, nil)
	srv.Store("archive", "events/source=prod/2026/11/27/a.log.gz", []byte("a"), now.Add(-20*time.Hour),
		&s3test.Object{LockMode: "COMPLIANCE", LockUntil: now.Add(-20*time.Hour).AddDate(0, 0, 397).Add(-time.Hour)})
	// the copy's newest backup, of the window 10:00
	ds := a.DataSet("lab")
	run := archivebucket.Runs(archivebucket.ScopeWindow, time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))[0]
	m := repository.Manifest{
		Format: 1, Kind: archivebucket.Kind, DataSet: ds, Run: run, Tier: archive.Tier, IntervalSeconds: 900, Recipients: []string{"age1x"},
		Payload: repository.Payload{Format: archivebucket.Format, Parts: []repository.Part{{Name: "data/00000.age", Size: 3, SHA256: "x"}}},
	}
	data, _ := json.Marshal(m)
	part, _ := ds.ObjectKey(run, "data/00000.age")
	manifestKey, _ := ds.ObjectKey(run, repository.ManifestName)
	copied := now.Add(-5 * time.Minute)
	srv.Store("b-r397", part, []byte("age"), copied, nil)
	srv.Store("b-r397", manifestKey, data, copied, nil)
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_newest_timestamp_seconds{dataset="logs/archive",location="region-a"} ` + itoa(newest.Unix()),
		`yoink_interval_seconds{dataset="logs/archive",location="region-a"} 900`,
		`yoink_newest_timestamp_seconds{dataset="logs/archive",location="region-b"} ` + itoa(copied.Unix()),
		`yoink_interval_seconds{dataset="logs/archive",location="region-b"} 900`,
		`yoink_object_lock_wrong{dataset="logs/archive",kind="shorter",location="region-a"} 1`,
		`yoink_object_lock_wrong{dataset="logs/archive",kind="shorter",location="region-b"} 0`,
		`yoink_reader_up{location="region-a"} 1`,
		`yoink_reader_up{location="region-b"} 1`,
		// the archive's own bucket holds its data without a run, the copy the newest point: two failure domains
		`yoink_point_domains{dataset="logs/archive"} 2`,
		`yoink_copy_planned{dataset="logs/archive",location="region-a"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
	if strings.Contains(out, "events/") || strings.Contains(out, "source=") {
		t.Fatal("a series names an object key")
	}
	// a source that cannot be listed says so and keeps what it showed
	srv.Refuse = func(method, bucket, key string) bool { return bucket == "archive" }
	r.Poll(context.Background())
	out = series(reg)
	if !strings.Contains(out, `yoink_reader_up{location="region-a"} 0`) ||
		!strings.Contains(out, `yoink_newest_timestamp_seconds{dataset="logs/archive",location="region-a"} `+itoa(newest.Unix())) {
		t.Fatalf("an unlisted archive:\n%s", out)
	}
}

func TestAnArchiveBucketThatStoppedKeepsItsNewestAndGrowsOld(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, r, reg := archiveReader(t, now)
	// the shipper stopped three days ago: nothing under today's or yesterday's dates
	stopped := now.AddDate(0, 0, -3)
	srv.Store("archive", "events/source=inner/2026/11/25/a.log.gz", []byte("a"), stopped, nil)
	r.Poll(context.Background())
	want := `yoink_newest_timestamp_seconds{dataset="logs/archive",location="region-a"} ` + itoa(stopped.Unix())
	if out := series(reg); !strings.Contains(out, want) {
		t.Fatalf("no %s in\n%s", want, out)
	}
	// and so it stays while nothing new arrives
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, want) {
		t.Fatalf("a second poll lost it:\n%s", out)
	}
}

func TestASnapshotRepositoryIsMeasuredByItsLatestObject(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv, r, reg := archiveReader(t, now)
	written := now.Add(-8 * time.Hour)
	srv.Store("snaps", "repo/index.latest", []byte("7"), written, nil)
	srv.Store("snaps", "repo/index.latest.bak", []byte("x"), now, nil)
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_newest_timestamp_seconds{dataset="search/snapshots",location="region-a"} ` + itoa(written.Unix()),
		`yoink_interval_seconds{dataset="search/snapshots",location="region-a"} 86400`,
		`yoink_reader_up{location="region-a"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in\n%s", want, out)
		}
	}
}
