package coordinator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

func TestTheCatalogClientTrustsOnlyAManifestOfThePointAndItsCatalog(t *testing.T) {
	catalog := []byte(`{"version":1}`)
	evidence := []byte(`[{"path":"/point/a","bytes":1,"digest":"sha256:` + strings.Repeat("a", 64) + `"}]`)
	var manifest []byte
	m := &repository.Manifest{
		Kind: "procedure", DataSet: repository.DataSet{Cluster: "east", Namespace: "shop", Name: "orders"}, Run: "20261127t120000z",
		Started: time.Now(), Finished: time.Now(), Recipients: []string{"age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"},
		Payload: repository.Payload{Format: repository.PointArchive, Size: 1, Parts: []repository.Part{{Name: "data/00000.age", Size: 1, SHA256: "x"}}},
		Checks:  map[string]string{"catalog": fmt.Sprintf("sha256:%x", sha256.Sum256(catalog)), "evidence": fmt.Sprintf("sha256:%x", sha256.Sum256(evidence))},
	}
	if err := repository.Commit(t.Context(), m, func(_ context.Context, _ string, body []byte) error { manifest = body; return nil }); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest))
	answer := broker.CatalogAnswer{Run: "r", Manifest: manifest, Catalog: catalog, Evidence: evidence}
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(file, []byte("projected\n"), 0o600)
	c := BrokerCatalogs{URL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	got, err := c.PointCatalog(t.Context(), "shop", "orders", id)
	if err != nil || got.Run != "r" || string(got.Catalog) != string(catalog) || len(got.Evidence) != 1 || got.Evidence[0].Path != "/point/a" || token != "Bearer projected" {
		t.Fatalf("declarations %+v %v (token %q)", got, err, token)
	}
	answer.Catalog = []byte(`{"version":2}`)
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", id); err == nil {
		t.Fatal("trusted a catalog its manifest does not vouch for")
	}
	answer.Catalog, answer.Evidence = catalog, []byte(`[]`)
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", id); err == nil {
		t.Fatal("trusted a file list its manifest does not vouch for")
	}
	answer.Evidence = evidence
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", "sha256:"+fmt.Sprintf("%064d", 0)); err == nil {
		t.Fatal("trusted another point's manifest")
	}
}

func TestABrokerOutageIsRetriedAndARefusalIsNot(t *testing.T) {
	status := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	file := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(file, []byte("t"), 0o600)
	c := BrokerCatalogs{URL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", "sha256:x"); !transient(err) {
		t.Fatalf("a restarting broker must be retried: %v", err)
	}
	status = http.StatusForbidden
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", "sha256:x"); err == nil || transient(err) {
		t.Fatalf("a refusal must end the Restore: %v", err)
	}
	srv.Close()
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", "sha256:x"); !transient(err) {
		t.Fatalf("an unreachable broker must be retried: %v", err)
	}
}

func TestAnOversizedAnswerIsRefusedAndNotCut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"run":"` + strings.Repeat("x", broker.MaxCatalogAnswer) + `"}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(file, []byte("t"), 0o600)
	c := BrokerCatalogs{URL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	if _, err := c.PointCatalog(t.Context(), "shop", "orders", "sha256:x"); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("an oversized answer must be refused as such: %v", err)
	}
}

// A point the broker says it cannot read is an error that carries the broker's words alone, for the DataSet's status.
func TestAPointTheBrokerCannotReadIsNamed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(broker.PickAnswer{Failed: "the manifest of the point of run r cannot be read"})
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(file, []byte("t"), 0o600)
	c := BrokerCatalogs{URL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	point, why, err := c.PickPoint(t.Context(), "shop", "orders", "oldest", "s", time.Now())
	var unreadable UnreadablePoint
	if point != "" || why != "" || !errors.As(err, &unreadable) || string(unreadable) != "the manifest of the point of run r cannot be read" {
		t.Fatalf("%q %q %v", point, why, err)
	}
}

// A broker of an earlier version has no /v1/oldest: that is an error, never an empty list of points.
func TestABrokerThatCannotNameTheOldestPointsIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "token")
	_ = os.WriteFile(file, []byte("t"), 0o600)
	c := BrokerCatalogs{URL: srv.URL, TokenFile: file, HTTP: srv.Client()}
	if points, why, err := c.OldestPoints(t.Context(), "shop", "orders"); err == nil || points != nil || why != "" {
		t.Fatalf("%v %q %v", points, why, err)
	}
}
