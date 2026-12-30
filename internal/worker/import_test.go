package worker_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// importRestores are the unfinished Restores of the successor that restore an import's point, by
// namespace/dataSet/point.
type importRestores map[string]broker.Source

func (r importRestores) Fetchable(_ context.Context, namespace, dataSet, point, _ string) (broker.Source, error) {
	src, ok := r[namespace+"/"+dataSet+"/"+point]
	if !ok {
		return broker.Source{}, os.ErrNotExist
	}
	return src, nil
}

// places holds the imports by name; an absent one is gone.
type places map[string]broker.ImportPlace

func (p places) Place(_ context.Context, name string) (broker.ImportPlace, error) {
	place, ok := p[name]
	if !ok {
		return broker.ImportPlace{}, errors.New("not found")
	}
	return place, nil
}

// A point sealed as cluster steel restores into a store of cluster lab through an import: lab's broker reads steel's
// repository with the import's reader key, never its own writer's, and hands lab's fetch Job the point's parts and the
// namespace's key the import holds. It refuses after the import expires, for a pair it does not list, once it is gone,
// and for a point no Restore of lab asks for.
func TestAPointOfAnotherClusterRestoresThroughAnImport(t *testing.T) {
	p, sealed, original := sealedPoint(t)
	// steel's repository admits a reader key issued for the import: it reads and lists, and writes nothing
	p.srv.Secrets["reader"] = "r"
	p.srv.Buckets[siteABackups].Policy["reader"] = []string{s3test.Get, s3test.List}
	p.srv.Buckets[siteAObjects].Policy["reader"] = []string{s3test.Get, s3test.List, s3test.GetVersion}
	// the program derives it from steel's restore master, which the broker reads as its file's text
	steelKey, err := repository.NamespaceIdentity([]byte(base64.RawURLEncoding.EncodeToString(p.master)), "steel", "web-app")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	place := broker.ImportPlace{
		Spec: api.ImportSpec{SourceCluster: "steel", Expires: now.Add(time.Hour).Format(time.RFC3339),
			Repositories: []api.ImportRepository{{Site: "site-a", Bucket: "region-a/" + siteABackups, ObjectBucket: "region-a/" + siteAObjects, Endpoint: "https://s3.region-a.example.com"}},
			DataSets:     []api.ImportPair{{From: "web-app/orders", To: "shop/orders"}}},
		Created: now.Add(-time.Hour), Credentials: store.Credentials{AccessKey: "reader", SecretKey: "r"},
		Identities: map[string]string{"web-app": steelKey.String()},
	}
	imports := places{"sw-1": place}
	// lab's broker: its own repository is empty, and its writer key may not read steel's
	p.srv.Secrets["lab-writer"] = "lw"
	p.srv.AddBucket("backup-lab-a-r30", "region-a", 30, map[string][]string{"lab-writer": {s3test.Put, s3test.Get, s3test.List}})
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "writer", "region-a"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "writer", "region-a", "access_key"), []byte("lab-writer"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "writer", "region-a", "secret_key"), []byte("lw"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "master"), []byte(strings.Repeat("m", 40)), 0o600)
	clock := now
	opened := map[string]string{}
	lab := &broker.Server{
		Config: broker.Config{Cluster: "lab", Region: "region-a", Site: "region-a", BackupBucket: "backup-lab-a-r30", RecordBucket: "backup-lab-a-r30", ObjectBucket: "backup-lab-a-r30",
			Escrow: []string{p.escrow.Recipient().String()}, KeyDir: filepath.Join(dir, "writer"), MasterFile: filepath.Join(dir, "master"),
			UploadFor: 15 * time.Minute, ReadFor: time.Hour, PartSize: 1000, Coordinator: "backup/yoink-coordinator"},
		Reviewer:  reviewer{"shop-fetch": "shop/yoink-fetch", "coordinator": "backup/yoink-coordinator"},
		Now:       func() time.Time { return clock },
		Fetchable: importRestores{"shop/orders/" + sealed.Point: {Import: "sw-1", DataSet: "web-app/orders", To: "shop/orders"}},
		Imports:   imports,
		Open: func(bucket string, creds store.Credentials) (store.Store, error) {
			c := p.srv.Client("region-a", creds.AccessKey)
			c.Creds = creds
			return c.Bucket(bucket), nil
		},
		OpenImport: func(repo api.ImportRepository, bucket string, creds store.Credentials) (store.Store, error) {
			region, name, _ := strings.Cut(bucket, "/")
			opened[name] = creds.AccessKey
			c := p.srv.Client(region, creds.AccessKey)
			c.Creds = creds
			return c.Bucket(name), nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reg := &metrics.Registry{}
	lab.Register(reg)
	srv := httptest.NewServer(lab.Handler(reg))
	t.Cleanup(srv.Close)
	labPlatform := &platform{srv: p.srv, broker: srv, server: lab}
	fetch := func() (worker.Fetched, error) {
		job := labPlatform.job(t, "shop-fetch")
		job.DataSet = "orders"
		return job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: t.TempDir(), Out: t.TempDir()})
	}

	// the coordinator reads the point's catalog through the import, naming steel's data set
	code, body := call(t, labPlatform, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Import: "sw-1"})
	var catalog broker.CatalogAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &catalog) != nil || string(catalog.Catalog) != `{"version":1,"procedure":{"spec":{}}}` || catalog.Run != sealed.Run {
		t.Fatalf("catalog through the import: %d %s", code, body)
	}
	// lab's fetch Job restores steel's point, decrypted with the key the import holds
	job := labPlatform.job(t, "shop-fetch")
	job.DataSet = "orders"
	out := t.TempDir()
	fetched, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: out, Out: t.TempDir()})
	if err != nil || fetched.Run != sealed.Run {
		t.Fatalf("fetch through the import: %+v %v", fetched, err)
	}
	want, _ := os.ReadFile(filepath.Join(original, "database.dump"))
	if got, err := os.ReadFile(filepath.Join(out, "database.dump")); err != nil || string(got) != string(want) {
		t.Fatalf("the imported point differs: %v", err)
	}
	if opened[siteABackups] != "reader" {
		t.Fatalf("steel's repository was opened with %q, not the import's reader key", opened[siteABackups])
	}

	// a pair the import does not list
	unlisted := place
	unlisted.Spec.DataSets = []api.ImportPair{{From: "web-app/orders", To: "shop/other"}}
	imports["sw-1"] = unlisted
	if _, err := fetch(); err == nil {
		t.Fatal("fetched through an import that does not list the pair")
	}
	// an import that expires more than a day after it was created
	overlong := place
	overlong.Created = now.Add(-2 * time.Hour)
	overlong.Spec.Expires = now.Add(23 * time.Hour).Format(time.RFC3339)
	imports["sw-1"] = overlong
	if _, err := fetch(); err == nil {
		t.Fatal("fetched through an import that lasts more than a day")
	}
	// after it expired
	imports["sw-1"] = place
	clock = now.Add(2 * time.Hour)
	if _, err := fetch(); err == nil {
		t.Fatal("fetched through an expired import")
	}
	if code, _ := call(t, labPlatform, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point, Import: "sw-1"}); code == http.StatusOK {
		t.Fatal("read a catalog through an expired import")
	}
	// once it is gone
	clock = now
	delete(imports, "sw-1")
	if _, err := fetch(); err == nil {
		t.Fatal("fetched through an import that is gone")
	}
}
