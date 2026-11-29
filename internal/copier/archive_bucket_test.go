package copier_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

type recipients struct {
	ids  map[string]*age.X25519Identity
	err  error
	asks []string
}

func (r *recipients) Recipients(_ context.Context, namespace string) ([]string, error) {
	r.asks = append(r.asks, namespace)
	if r.err != nil {
		return nil, r.err
	}
	return []string{r.ids["escrow"].Recipient().String(), r.ids[namespace].Recipient().String()}, nil
}

func newRecipients() *recipients {
	r := &recipients{ids: map[string]*age.X25519Identity{}}
	for _, n := range []string{"escrow", "logs"} {
		r.ids[n], _ = age.GenerateX25519Identity()
	}
	return r
}

var archive = config.ArchiveBucket{Namespace: "logs", Name: "archive", Tier: "logs-archive", Prefix: "events/"}

func archiveStand(t *testing.T, now time.Time) *s3test.Server {
	t.Helper()
	srv := s3test.New(map[string]string{"shipper": "r", "copier": "c", "restore": "x", "writer": "w"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	pairBuckets(srv)
	srv.AddBucket("archive", "region-a", 397, map[string][]string{
		"shipper": {s3test.Put},
		"copier":  {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion},
	})
	srv.AddBucket("b-r397", "region-b", 397, map[string][]string{"copier": {s3test.Put, s3test.List}, "restore": {s3test.Get, s3test.List}})
	return srv
}

func archiveCopier(t *testing.T, srv *s3test.Server, r copier.RecipientSource, now time.Time) *copier.Copier {
	p := config.Platform{Cluster: "lab", ArchiveBuckets: []config.ArchiveBucket{archive}}
	c := copierOf(srv, p, placementtest.Read(t, spec("archive")))
	c.Recipients, c.ScanDays, c.Now = r, 3, func() time.Time { return now }
	return c
}

// backups reads every complete backup of the archive's data set in the remote bucket, decrypting it with the
// namespace's key: its scope, start and the keys and versions it holds
func backups(t *testing.T, srv *s3test.Server, id *age.X25519Identity) map[string][]string {
	t.Helper()
	ctx := context.Background()
	c := srv.Client("region-b", "restore")
	objects, err := c.List(ctx, "b-r397", "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for _, b := range repository.Catalog(objects)[archive.DataSet("lab")] {
		data, _ := c.Get(ctx, "b-r397", b.Dir+repository.ManifestName, 1<<20)
		m, err := repository.ReadManifest(data)
		if err != nil || m.Kind != archivebucket.Kind || m.Payload.Format != archivebucket.Format || m.Tier != archive.Tier {
			t.Fatalf("manifest %s: %v %+v", b.Dir, err, m)
		}
		scope, start := archivebucket.RunOf(m.Run)
		var plain bytes.Buffer
		if err := repository.Fetch(ctx, repository.BucketGetter(c.Bucket("b-r397"), b), m, &plain, id); err != nil {
			t.Fatal(err)
		}
		entries := []string{}
		n, _, err := archivebucket.Read(&plain, func(e archivebucket.Entry, body io.Reader) error {
			got, _ := io.ReadAll(body)
			entries = append(entries, e.Key+"="+string(got))
			return nil
		})
		if err != nil || fmt.Sprint(n) != m.Checks["objects"] || m.Engine["scope"] != string(scope) {
			t.Fatalf("%s: %d entries, checks %v, engine %v: %v", m.Run, n, m.Checks, m.Engine, err)
		}
		k := string(scope) + " " + start.Format(time.RFC3339)
		if _, twice := out[k]; twice {
			t.Fatalf("%s has two backups", k)
		}
		out[k] = entries
	}
	return out
}

func TestTheArchiveIsCopiedOncePerArrivalWindowAndItsLateVersionsOncePerDay(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	put := func(key, body string, arrived time.Time) { srv.Store("archive", key, []byte(body), arrived, nil) }
	put("events/source=inner/2026/11/28/a.log.gz", "a", now.Add(-35*time.Minute)) // window 10:00, closed
	put("events/source=prod/2026/11/27/b.log.gz", "b", now.Add(-31*time.Minute))  // the day before: window 10:00
	put("events/source=inner/2026/11/28/c.log.gz", "c", now.Add(-20*time.Minute)) // window 10:15, not settled yet
	put("events/source=prod/2026/11/27/d.log.gz", "d", now.Add(-26*time.Hour))    // window 08:30 of yesterday
	put("events/source=prod/2026/11/25/e.log.gz", "e", now.Add(-26*time.Hour))    // late: arrived yesterday
	put("events/source=prod/2026/11/27/d.log.gz", "d2", now.Add(-25*time.Hour))   // a second version of d
	put("events/source=prod/2026/10/01/f.log.gz", "f", now.Add(-26*time.Hour))    // older than the scan
	r := newRecipients()
	c := archiveCopier(t, srv, r, now)
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := backups(t, srv, r.ids["logs"])
	want := map[string][]string{
		"window 2026-11-28T10:00:00Z": {"events/source=inner/2026/11/28/a.log.gz=a", "events/source=prod/2026/11/27/b.log.gz=b"},
		"window 2026-11-27T08:30:00Z": {"events/source=prod/2026/11/27/d.log.gz=d"},
		"window 2026-11-27T09:30:00Z": {"events/source=prod/2026/11/27/d.log.gz=d2"},
		"late 2026-11-27T00:00:00Z":   {"events/source=prod/2026/11/25/e.log.gz=e"},
	}
	for k, entries := range want {
		if strings.Join(got[k], ",") != strings.Join(entries, ",") {
			t.Errorf("%s: %v", k, got[k])
		}
	}
	// every other closed window of the scan has its backup too, empty, so that no window is copied twice
	windows, late := 0, 0
	for k, entries := range got {
		if strings.HasPrefix(k, "late ") {
			late++
		} else {
			windows++
		}
		if _, named := want[k]; !named && len(entries) != 0 {
			t.Errorf("%s holds %v", k, entries)
		}
	}
	// 3 days back from 10:40: the windows from 2026-11-25T10:30 to 10:00 today, and the late runs of 11-25 to 11-27
	if windows != 3*96-1 || late != 3 {
		t.Errorf("%d window backups, %d late ones", windows, late)
	}
	if len(r.asks) == 0 || r.asks[0] != "logs" {
		t.Errorf("recipients asked for %v", r.asks)
	}

	// the next pass copies only what it has not: the window of c once it is settled
	before := len(srv.Keys("b-r397"))
	later := now.Add(15 * time.Minute)
	c = archiveCopier(t, srv, r, later)
	srv.Now = func() time.Time { return later }
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = backups(t, srv, r.ids["logs"])
	if strings.Join(got["window 2026-11-28T10:15:00Z"], ",") != "events/source=inner/2026/11/28/c.log.gz=c" {
		t.Errorf("window 10:15: %v", got["window 2026-11-28T10:15:00Z"])
	}
	// one window more (10:15) and the one that entered the scan (11-25 10:30 left it, 10:45 is not settled): its part
	// and its manifest
	if added := len(srv.Keys("b-r397")) - before; added != 2 {
		t.Errorf("added %d objects", added)
	}
}

func TestAFailedAttemptLeavesItsRunAndTheNextTakesAnother(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	srv.Store("archive", "events/source=inner/2026/11/28/a.log.gz", []byte("a"), now.Add(-35*time.Minute), nil)
	r := newRecipients()
	ds := archive.DataSet("lab")
	// an earlier attempt wrote a part of the window's first run and failed before its manifest
	first := archivebucket.Runs(archivebucket.ScopeWindow, time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))
	key, _ := ds.ObjectKey(first[0], repository.PartName(0))
	srv.Store("b-r397", key, []byte("age-encryption.org/v1\nbroken"), now.Add(-10*time.Minute), nil)
	if _, err := archiveCopier(t, srv, r, now).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir, _ := ds.BackupDir(first[1])
	if srv.Object("b-r397", dir+repository.ManifestName) == nil {
		t.Fatalf("the window's backup takes the next run: %v", srv.Keys("b-r397"))
	}
}

func TestNoRecipientsCopyNothing(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	srv.Store("archive", "events/source=inner/2026/11/28/a.log.gz", []byte("a"), now.Add(-35*time.Minute), nil)
	r := newRecipients()
	r.err = errors.New("broker down")
	if _, err := archiveCopier(t, srv, r, now).Once(context.Background()); err == nil {
		t.Fatal("without the broker's recipients the copier fails")
	}
	if keys := srv.Keys("b-r397"); len(keys) != 0 {
		t.Fatalf("wrote %v", keys)
	}
	if _, err := archiveCopier(t, srv, nil, now).Once(context.Background()); err == nil {
		t.Fatal("a copier without a recipient source fails")
	}
}

// An archive's pass holds the versions of three event dates at a time, not its whole scan: the first pass of the SIEM's
// archive listed a month of batches into memory and ran out of it (OOMKilled, 2026-11-29). Its backlog runs in bounded
// steps, the newest windows first, and the next pass takes the rest.
func TestAnArchivePassHoldsThreeDatesOfVersionsAndTakesItsBacklogInSteps(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	const perDay, days = 40, 12
	for d := 0; d < days; d++ {
		date := now.Truncate(24*time.Hour).AddDate(0, 0, -d)
		for n := 0; n < perDay; n++ {
			arrived := date.Add(time.Duration(n) * 30 * time.Minute)
			if arrived.After(now.Add(-time.Hour)) {
				arrived = now.Add(-time.Hour)
			}
			srv.Store("archive", fmt.Sprintf("events/source=inner/%s/%02d.log.gz", date.Format("2006/01/02"), n), []byte("x"), arrived, nil)
		}
	}
	peak := 0
	*copier.ListingHeld = func(held int) { peak = max(peak, held) }
	t.Cleanup(func() { *copier.ListingHeld = func(int) {} })
	r := newRecipients()
	c := archiveCopier(t, srv, r, now)
	c.ScanDays = days
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if peak > 3*perDay {
		t.Errorf("the listing held %d versions, more than three dates' %d of %d", peak, 3*perDay, perDay*days)
	}
	got := backups(t, srv, r.ids["logs"])
	windows := 0
	for k := range got {
		if strings.HasPrefix(k, "window ") {
			windows++
		}
	}
	// the scan's windows are more than one pass takes: the newest four days' first
	if windows != 4*96 || got["window 2026-11-28T09:30:00Z"] == nil {
		t.Errorf("%d window backups after one pass (copied %d)", windows, res.Copied)
	}
	// the next pass takes the next step of the backlog
	c = archiveCopier(t, srv, r, now)
	c.ScanDays = days
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	more := 0
	for k := range backups(t, srv, r.ids["logs"]) {
		if strings.HasPrefix(k, "window ") {
			more++
		}
	}
	if more != 2*4*96 {
		t.Errorf("%d window backups after two passes", more)
	}
}

// While an archive's windows are more than a pass copies, its late days wait for the pass that takes the last of them:
// a late day needs its whole scan listed, which a backlog's pass would spend its time on.
func TestTheLateDaysWaitForTheWindowBacklog(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	srv.Store("archive", "events/source=prod/2026/11/25/e.log.gz", []byte("e"), now.Add(-26*time.Hour), nil) // late
	r := newRecipients()
	c := archiveCopier(t, srv, r, now)
	c.ScanDays = 5 // 480 windows, more than one pass copies
	res, err := c.Once(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for k := range backups(t, srv, r.ids["logs"]) {
		if strings.HasPrefix(k, "late ") {
			t.Fatalf("a late day was copied while windows were left: %s (%+v)", k, res)
		}
	}
	if res.Deferred == 0 {
		t.Fatalf("the windows and late days left are not deferred: %+v", res)
	}
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := backups(t, srv, r.ids["logs"])["late 2026-11-27T00:00:00Z"]; strings.Join(got, ",") != "events/source=prod/2026/11/25/e.log.gz=e" {
		t.Fatalf("the late day is not copied once the backlog is: %v", got)
	}
}
