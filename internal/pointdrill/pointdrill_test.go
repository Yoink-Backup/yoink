package pointdrill_test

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
	"sort"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/pointdrill"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

type accounts map[string]string

func (a accounts) Review(_ context.Context, token string) (string, string, error) {
	ns, sa, _ := strings.Cut(a[token], "/")
	return ns, sa, nil
}

var ds = repository.DataSet{Cluster: "lab", Namespace: "search", Name: "snapshots"}

type stand struct {
	srv    *s3test.Server
	broker *httptest.Server
	tokens string
	now    time.Time
}

func setup(t *testing.T) *stand {
	t.Helper()
	now := time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"writer": "w", "copier": "c", "reader": "r"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	srv.AddBucket("snaps", "region-a", 30, map[string][]string{"copier": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion}})
	for _, b := range []string{"a-r30", "a-r60"} {
		srv.AddBucket(b, "region-a", 30, map[string][]string{"copier": {s3test.List, s3test.Get}})
	}
	srv.AddBucket("b-r30", "region-b", 30, map[string][]string{"copier": {s3test.Put, s3test.List}, "reader": {s3test.Get, s3test.List}})
	srv.AddBucket("b-r60", "region-b", 60, map[string][]string{"copier": {s3test.Put, s3test.List, s3test.Get}, "reader": {s3test.Get, s3test.List}})
	srv.AddBucket("records", "region-a", 730, map[string][]string{"writer": {s3test.Put}, "reader": {s3test.Get, s3test.List}})
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "master"), []byte(rand.Text()+rand.Text()+"\n"), 0o600)
	// one key directory per site (config.Key): the broker reads its region's
	keys := filepath.Join(dir, "writer")
	_ = os.MkdirAll(filepath.Join(keys, "region-a"), 0o700)
	_ = os.WriteFile(filepath.Join(keys, "region-a", "access_key"), []byte("writer"), 0o600)
	_ = os.WriteFile(filepath.Join(keys, "region-a", "secret_key"), []byte("w"), 0o600)
	escrow, _ := age.GenerateX25519Identity()
	b := &broker.Server{
		Config: broker.Config{
			Cluster: "lab", Region: "region-a", Site: "region-a", RecordBucket: "records", Escrow: []string{escrow.Recipient().String()},
			KeyDir: keys, MasterFile: filepath.Join(dir, "master"), UploadFor: 15 * time.Minute,
			Copier: "backup/backup-copier", Drill: "backup/backup-drill", DrillDataSets: []string{ds.String()},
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
	s := &stand{srv: srv, broker: httptest.NewServer(b.Handler(reg)), tokens: t.TempDir(), now: now}
	t.Cleanup(s.broker.Close)
	for _, token := range []string{"copier", "drill"} {
		_ = os.WriteFile(filepath.Join(s.tokens, token), []byte(token), 0o600)
	}
	files := map[string]string{
		"repo/index-3": "generation", "repo/index.latest": "3", "repo/snap-x.dat": "snapshot",
		"repo/indices/big/0/__a": strings.Repeat("b", 100), "repo/indices/big/meta-1.dat": "m",
		"repo/indices/small/0/__a": "s", "repo/indices/small/meta-1.dat": "m",
	}
	for k, v := range files {
		srv.Store("snaps", k, []byte(v), now.Add(-time.Hour), nil)
	}
	// the copier's placement: the two sites' points and objects, the records at region-a, and the snapshot
	// repository's plan search, whose points are made in region-b's points
	spec := placementtest.Two("region-a", "region-b", map[string]placementtest.Stores{
		"r30": {A: "a-r30", B: "b-r30", Days: 30}, "r60": {A: "a-r60", B: "b-r60", Days: 60}, "r730": {A: "records", Days: 730},
	}).Source("search", placementtest.Store{Bucket: "snaps", Days: 30}, "r30", placementtest.Store{})
	c := &copier.Copier{
		Platform: config.Platform{Cluster: "lab", SnapshotRepositories: []config.SnapshotRepository{
			{Namespace: ds.Namespace, Name: ds.Name, Tier: "search", Prefix: "repo/", Latest: "index.latest"},
		}},
		Placement: placementtest.Read(t, spec),
		Store: func(_ string, st placement.Store) (store.Store, error) {
			return srv.Client(st.Region, "copier").Bucket(st.Bucket), nil
		},
		Recipients: &broker.RecipientsClient{URL: s.broker.URL, TokenFile: filepath.Join(s.tokens, "copier"), HTTP: s.broker.Client()},
		Now:        func() time.Time { return now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *stand) drill(out io.Writer) *pointdrill.Drill {
	return &pointdrill.Drill{
		DataSet: ds, Points: s.srv.Client("region-b", "reader").Bucket("b-r30"), Objects: s.srv.Client("region-b", "reader").Bucket("b-r60"),
		Broker: &broker.DrillClient{URL: s.broker.URL, TokenFile: filepath.Join(s.tokens, "drill"), HTTP: s.broker.Client()},
		HTTP:   s.srv.Server.Client(), Version: "test", Now: func() time.Time { return s.now.Add(time.Minute) }, Out: out,
	}
}

func (s *stand) record(t *testing.T) worker.Record {
	t.Helper()
	keys := s.srv.Keys("records")
	if len(keys) != 1 {
		t.Fatalf("records %v", keys)
	}
	var rec worker.Record
	_ = json.Unmarshal(s.srv.Object("records", keys[0]).Body, &rec)
	return rec
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, _ error) error {
		if !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func TestTheDrillFetchesTheMetadataAndTheSmallestDataSetAndRecordsTheEnginesChecks(t *testing.T) {
	s := setup(t)
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	var out bytes.Buffer
	d := s.drill(&out)
	if err := d.Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}, Smallest: []string{"repo/indices/"}}, dir, state); err != nil {
		t.Fatal(err)
	}
	want := "repo/index-3,repo/index.latest,repo/indices/small/0/__a,repo/indices/small/meta-1.dat,repo/snap-x.dat"
	if got := strings.Join(files(t, dir), ","); got != want {
		t.Fatalf("fetched %s", got)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "repo/indices/small/0/__a")); string(body) != "s" {
		t.Fatalf("content %q", body)
	}
	result := filepath.Join(t.TempDir(), "result.json")
	_ = os.WriteFile(result, []byte(`{"checks":[{"name":"restore","result":"PASS","detail":"1 index"},{"name":"documents","result":"PASS","detail":"42"}]}`), 0o600)
	rec, err := d.Record(context.Background(), state, result)
	if err != nil || rec.Result != "PASS" || len(rec.Checks) != 3 || rec.Backup == "" || rec.DataAgeSeconds <= 0 {
		t.Fatalf("record %+v: %v", rec, err)
	}
	if stored := s.record(t); stored.Result != "PASS" || stored.Run != rec.Run || stored.DataSet != ds.Name {
		t.Fatalf("stored %+v", stored)
	}
	if strings.Contains(out.String(), "indices") || strings.Contains(out.String(), "repo/") {
		t.Fatalf("the output names a file: %s", out.String())
	}
}

func TestADrillWhoseEngineFoundNothingFails(t *testing.T) {
	s := setup(t)
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	d := s.drill(io.Discard)
	if err := d.Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}}, dir, state); err != nil {
		t.Fatal(err)
	}
	rec, err := d.Record(context.Background(), state, filepath.Join(dir, "missing.json"))
	if err == nil || rec.Result != "FAIL" || s.record(t).Result != "FAIL" {
		t.Fatalf("a drill without the engine's result passed: %+v %v", rec, err)
	}
}

func TestAFailedFetchIsRecorded(t *testing.T) {
	s := setup(t)
	state := filepath.Join(t.TempDir(), "state.json")
	d := s.drill(io.Discard)
	if err := d.Fetch(context.Background(), pointdrill.Selection{Top: []string{"nothing/"}}, t.TempDir(), state); err == nil {
		t.Fatal("an empty selection fetched")
	}
	result := filepath.Join(t.TempDir(), "result.json")
	_ = os.WriteFile(result, []byte(`{"checks":[{"name":"restore","result":"PASS"}]}`), 0o600)
	if rec, err := d.Record(context.Background(), state, result); err == nil || rec.Result != "FAIL" {
		t.Fatalf("a failed fetch passed: %+v", rec)
	}
}

func TestTheFetchedFilesAreReadableByThePodsGroupOnly(t *testing.T) {
	s := setup(t)
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	if err := s.drill(io.Discard).Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}}, dir, state); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "repo/index-3"))
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v: %v", info.Mode(), err)
	}
}

func TestAFailedFetchRecordsNoFileName(t *testing.T) {
	s := setup(t)
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	// a file the fetch would write exists already
	_ = os.MkdirAll(filepath.Join(dir, "repo"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "repo", "index-3"), nil, 0o600)
	var out bytes.Buffer
	err := s.drill(&out).Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}}, dir, state)
	data, _ := os.ReadFile(state)
	if err == nil || strings.Contains(string(data), "index-3") || strings.Contains(err.Error(), "index-3") || strings.Contains(out.String(), "index-3") {
		t.Fatalf("the failure names the file: %v %s %s", err, data, out.String())
	}
}

// The objects store is a store of its own, here in another region than the points' store: the drill reads the objects
// with its client, and a read of them with the points store's client would fail.
func TestTheDrillReadsTheObjectsWithTheObjectsStoresClient(t *testing.T) {
	s := setup(t)
	s.srv.AddBucket("c-r60", "region-c", 60, map[string][]string{"reader": {s3test.Get, s3test.List}})
	for _, k := range s.srv.Keys("b-r60") {
		o := s.srv.Object("b-r60", k)
		s.srv.Store("c-r60", k, o.Body, o.LastModified, nil)
	}
	delete(s.srv.Buckets, "b-r60")
	d := s.drill(io.Discard)
	d.Objects = s.srv.Client("region-c", "reader").Bucket("c-r60")
	dir, state := t.TempDir(), filepath.Join(t.TempDir(), "state.json")
	if err := d.Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}}, dir, state); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(filepath.Join(dir, "repo/index.latest")); string(body) != "3" {
		t.Fatalf("content %q", body)
	}
	// the points store's client reads the objects store's bucket in the other region with the wrong signature
	d.Objects = d.Points
	if err := d.Fetch(context.Background(), pointdrill.Selection{Top: []string{"repo/"}}, t.TempDir(), filepath.Join(t.TempDir(), "state.json")); err == nil {
		t.Fatal("the objects were read with the points store's client")
	}
}
