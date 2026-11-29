package archivedrill_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/archivedrill"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

type accounts map[string]string

func (a accounts) Review(_ context.Context, token string) (string, string, error) {
	ns, sa, _ := strings.Cut(a[token], "/")
	return ns, sa, nil
}

var archive = config.ArchiveBucket{Namespace: "logs", Name: "archive", Tier: "logs", Prefix: "events/"}

var platform = config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60", ArchiveBuckets: []config.ArchiveBucket{archive}}

// spec is the two-site placement with the archive bucket's plan logs: its bucket archive at region-a, copied to b-r397
// at region-b.
func spec() placementtest.Spec {
	return placementtest.Pair().
		Source("logs", placementtest.Store{Bucket: "archive", Days: 397}, "r397", placementtest.Store{Bucket: "b-r397", Days: 397})
}

// threeSites is spec with a third copy, far at region-c, which reads from remote.
func threeSites() placementtest.Spec {
	s := spec()
	s.Sites["region-c"] = map[string]placementtest.Store{"r397": {Bucket: "c-r397", Days: 397}, "r60": {Bucket: "c-r60", Days: 60}}
	plan := s.Plans["logs"]
	plan.Copies = append(plan.Copies, placementtest.Copy{Name: "far", Site: "region-c", Class: "r397", From: []string{"remote"}})
	s.Plans["logs"] = plan
	return s
}

// source is the archive bucket resolved by the stand's placement.
func (s *stand) source(t *testing.T) config.Source {
	t.Helper()
	sources, err := platform.Sources(placementtest.Read(t, s.spec))
	if err != nil || len(sources) != 1 {
		t.Fatalf("%v %v", sources, err)
	}
	return sources[0]
}

type stand struct {
	srv    *s3test.Server
	broker *httptest.Server
	tokens string
	now    time.Time
	spec   placementtest.Spec
}

func setup(t *testing.T) *stand { return setupWith(t, spec()) }

func setupWith(t *testing.T, spec placementtest.Spec) *stand {
	t.Helper()
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"writer": "w", "copier": "c", "reader": "r"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	srv.AddBucket("archive", "region-a", 397, map[string][]string{
		"copier": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion},
		"reader": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion},
	})
	srv.AddBucket("b-r397", "region-b", 397, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}, "reader": {s3test.Get, s3test.List}})
	srv.AddBucket("c-r397", "region-c", 397, map[string][]string{"copier": {s3test.Put, s3test.List}, "reader": {s3test.Get, s3test.List}})
	// the two sites' stores, which the copier lists; the broker's records go to region-a's r730
	for site, prefix := range map[string]string{"region-a": "a", "region-b": "b"} {
		for class, days := range map[string]int{"r30": 30, "r60": 60, "r730": 730} {
			srv.AddBucket(prefix+"-"+class, site, days, map[string][]string{"copier": {s3test.Put, s3test.Get, s3test.List}})
		}
	}
	srv.AddBucket("a-r730", "region-a", 730, map[string][]string{"writer": {s3test.Put}, "reader": {s3test.Get, s3test.List}, "copier": {s3test.Get, s3test.List}})
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "master"), []byte(rand.Text()+rand.Text()+"\n"), 0o600)
	keys := filepath.Join(dir, "writer")
	_ = os.MkdirAll(filepath.Join(keys, "region-a"), 0o700) // the writer key of the broker's region
	_ = os.WriteFile(filepath.Join(keys, "region-a", "access_key"), []byte("writer"), 0o600)
	_ = os.WriteFile(filepath.Join(keys, "region-a", "secret_key"), []byte("w"), 0o600)
	escrow, _ := age.GenerateX25519Identity()
	b := &broker.Server{
		Config: broker.Config{
			Cluster: "lab", Region: "region-a", Site: "region-a", RecordBucket: "a-r730", Escrow: []string{escrow.Recipient().String()},
			KeyDir: keys, MasterFile: filepath.Join(dir, "master"), UploadFor: 15 * time.Minute,
			Copier: "backup/backup-copier", Drill: "backup/backup-drill", DrillDataSets: []string{"logs/archive"},
		},
		Reviewer: accounts{"copier": "backup/backup-copier", "drill": "backup/backup-drill"},
		Now:      func() time.Time { return now },
		Open: func(bucket string, creds store.Credentials) (store.Store, error) {
			c := srv.Client("region-a", creds.AccessKey)
			c.Creds = creds
			return c.Bucket(bucket), nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reg := &metrics.Registry{}
	b.Register(reg)
	s := &stand{srv: srv, broker: httptest.NewServer(b.Handler(reg)), tokens: t.TempDir(), now: now, spec: spec}
	t.Cleanup(s.broker.Close)
	for _, token := range []string{"copier", "drill"} {
		_ = os.WriteFile(filepath.Join(s.tokens, token), []byte(token), 0o600)
	}
	// the shipper's objects, and their copy
	for i, body := range []string{"one", "two", "three"} {
		srv.Store("archive", "events/source=a/2026/11/28/"+string(rune('a'+i))+".log.gz", []byte(body), now.Add(-35*time.Minute), nil)
	}
	c := &copier.Copier{
		Platform: platform, Placement: placementtest.Read(t, spec),
		Store: func(_ string, st placement.Store) (store.Store, error) {
			return srv.Client(st.Region, "copier").Bucket(st.Bucket), nil
		},
		Recipients: &broker.RecipientsClient{URL: s.broker.URL, TokenFile: filepath.Join(s.tokens, "copier"), HTTP: s.broker.Client()},
		ScanDays:   1, Now: func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *stand) drill(out io.Writer) *archivedrill.Drill {
	return &archivedrill.Drill{
		Cluster: "lab", Store: func(_ string, st placement.Store) (store.Store, error) {
			return s.srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
		},
		Broker: &broker.DrillClient{URL: s.broker.URL, TokenFile: filepath.Join(s.tokens, "drill"), HTTP: s.broker.Client()},
		HTTP:   s.srv.Server.Client(), Version: "test", Now: func() time.Time { return s.now.Add(time.Minute) }, Out: out,
	}
}

func (s *stand) record(t *testing.T) worker.Record {
	t.Helper()
	objects, err := s.srv.Client("region-a", "reader").List(context.Background(), "a-r730", "")
	if err != nil || len(objects) != 1 {
		t.Fatalf("records %v %v", objects, err)
	}
	var rec worker.Record
	if err := json.Unmarshal(s.srv.Object("a-r730", objects[0].Key).Body, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestTheDrillRestoresTheNewestCopyAndChecksEveryVersionAgainstItsSource(t *testing.T) {
	s := setup(t)
	var out bytes.Buffer
	recs, err := s.drill(&out).Run(context.Background(), s.source(t))
	rec := recs[0]
	if err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if rec.Result != "PASS" || rec.Type != "drill" || rec.Tier != archive.Tier || !rec.CopyDeleted || rec.Backup == "" {
		t.Fatalf("record %+v", rec)
	}
	if stored := s.record(t); stored.Result != "PASS" || stored.Run != rec.Run || stored.DataSet != "archive" || stored.Namespace != "logs" {
		t.Fatalf("stored record %+v", stored)
	}
	if !strings.Contains(out.String(), "3 of 3 versions match their source") || strings.Contains(out.String(), "events/") {
		t.Fatalf("output %q", out.String())
	}
	if rec.DataAgeSeconds <= 0 || rec.RTOSeconds < 0 {
		t.Fatalf("times %+v", rec)
	}
}

func TestADrillWhoseCopyDiffersFromItsSourceFails(t *testing.T) {
	s := setup(t)
	// the source's version is not what the copy holds
	o := s.srv.Object("archive", "events/source=a/2026/11/28/b.log.gz")
	o.Body = []byte("TWO")
	var out bytes.Buffer
	recs, err := s.drill(&out).Run(context.Background(), s.source(t))
	rec := recs[0]
	if err == nil || rec.Result != "FAIL" {
		t.Fatalf("a differing version passed: %+v %v", rec, err)
	}
	if stored := s.record(t); stored.Result != "FAIL" {
		t.Fatalf("stored %+v", stored)
	}
	if !strings.Contains(out.String(), "2 of 3 versions match their source") {
		t.Fatalf("output %q", out.String())
	}
}

// The drill tests the newest point at every copy of the archive's plan beyond its bucket, one record per site.
func TestTheDrillTestsEveryCopyOfItsPlan(t *testing.T) {
	s := setupWith(t, threeSites())
	var out bytes.Buffer
	recs, err := s.drill(&out).Run(context.Background(), s.source(t))
	if err != nil || len(recs) != 2 {
		t.Fatalf("%v %+v: %s", err, recs, out.String())
	}
	sites := map[string]string{}
	for _, rec := range recs {
		sites[rec.Site] = rec.Result
	}
	if sites["region-b"] != "PASS" || sites["region-c"] != "PASS" || recs[0].Run == recs[1].Run {
		t.Fatalf("records %+v", recs)
	}
	if keys := s.srv.Keys("a-r730"); len(keys) != 2 {
		t.Fatalf("stored records %v", keys)
	}
}
