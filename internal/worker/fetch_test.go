package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// restorable holds the points an open procedure Restore asks for, by namespace/dataSet/point, and @site for one whose
// schedule names a site.
type restorable map[string]bool

func (r restorable) Fetchable(_ context.Context, namespace, dataSet, point, site string) (broker.Source, error) {
	key := namespace + "/" + dataSet + "/" + point
	if site != "" {
		key += "@" + site
	}
	if !r[key] {
		return broker.Source{}, os.ErrNotExist
	}
	return broker.Source{}, nil
}

// sealedPoint seals the fixture's point and returns its ID and the original point directory.
func sealedPoint(t *testing.T) (*platform, worker.Sealed, string) {
	t.Helper()
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	job.DataSet = "orders"
	sealed, err := job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch", "web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	return p, sealed, point
}

func TestTheCoordinatorReadsAPointsCatalogAndNobodyElse(t *testing.T) {
	p, sealed, _ := sealedPoint(t)
	req := broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point}
	code, body := call(t, p, "coordinator", "/v1/catalog", req)
	var answer broker.CatalogAnswer
	if code != http.StatusOK || json.Unmarshal([]byte(body), &answer) != nil || string(answer.Catalog) != `{"version":1,"procedure":{"spec":{}}}` || answer.Run != sealed.Run || len(answer.Evidence) == 0 {
		t.Fatalf("catalog: %d %s", code, body)
	}
	for _, token := range []string{"web-app-fetch", "web-app-seal"} {
		if code, _ := call(t, p, token, "/v1/catalog", req); code == http.StatusOK {
			t.Fatalf("%s read a catalog", token)
		}
	}
	req.Point = "sha256:" + string(bytes.Repeat([]byte("0"), 64))
	if code, _ := call(t, p, "coordinator", "/v1/catalog", req); code != http.StatusNotFound {
		t.Fatalf("an unknown point answered %d", code)
	}
}

func TestAFetchRestoresThePointAnOpenRestoreAsksFor(t *testing.T) {
	p, sealed, original := sealedPoint(t)
	job := p.job(t, "web-app-fetch")
	job.DataSet = "orders"
	dir, out := t.TempDir(), t.TempDir()
	fetched, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: dir, Out: out})
	if err != nil {
		t.Fatal(err)
	}
	if fetched.Run != sealed.Run || fetched.Files != 2 {
		t.Fatalf("fetched %+v", fetched)
	}
	for _, rel := range []string{"database.dump", "meta/database.json"} {
		want, _ := os.ReadFile(filepath.Join(original, rel))
		got, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s differs after the fetch: %v", rel, err)
		}
	}
	if c, _ := os.ReadFile(filepath.Join(out, "catalog.json")); string(c) != `{"version":1,"procedure":{"spec":{}}}` {
		t.Fatal("the fetch must hand over the point's catalog")
	}
	if _, err := os.Stat(filepath.Join(out, "evidence.json")); err != nil {
		t.Fatal("the fetch must hand over the steps' evidence")
	}
	// a point no open Restore names gets nothing, and a fetch account reads nothing else
	other := p.job(t, "web-app-fetch")
	other.DataSet = "orders"
	if _, err := other.Fetch(context.Background(), worker.FetchInput{Point: "sha256:" + string(bytes.Repeat([]byte("1"), 64)), Dir: t.TempDir(), Out: t.TempDir()}); err == nil {
		t.Fatal("fetched a point no Restore asks for")
	}
	if code, _ := call(t, p, "web-app-fetch", "/v1/begin", map[string]string{"dataSet": "orders", "dataSetKind": repository.KindProcedure, "backup": "x"}); code == http.StatusOK {
		t.Fatal("the fetch account began a run")
	}
}
