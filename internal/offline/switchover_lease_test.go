package offline

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// leaseCluster serves the switchover Lease of one cluster, held by holder, and counts its deletions.
func leaseCluster(t *testing.T, holder string) (keys string, deleted func() int) {
	t.Helper()
	var mu sync.Mutex
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/yoink-switchover" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
				"metadata": map[string]any{"name": "yoink-switchover", "namespace": "kube-system", "uid": "u-1"},
				"spec":     map[string]any{"holderIdentity": holder, "renewTime": "2026-12-14T03:35:37.000000Z"},
			})
		case http.MethodDelete:
			mu.Lock()
			deletes++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Success"})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	keys = t.TempDir()
	if err := os.WriteFile(filepath.Join(keys, "server"), []byte(srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	return keys, func() int { mu.Lock(); defer mu.Unlock(); return deletes }
}

// switchover release-lease --run gives back the Lease a run whose directory is gone holds, in each cluster given:
// only one that run holds, and it says whose Lease it left alone.
func TestReleaseLeaseGivesBackTheLeasesOfARunWithoutItsDirectory(t *testing.T) {
	ours, oursDeleted := leaseCluster(t, "sw-20261214t033537z-da1c unknown")
	theirs, theirsDeleted := leaseCluster(t, "sw-2 another person")
	args := []string{"switchover", "release-lease", "--run", "sw-20261214t033537z-da1c", "--bind", "sourceApi=" + ours, "--bind", "targetApi=" + theirs}
	var out, errs bytes.Buffer
	t.Setenv("PATH", t.TempDir())
	if code := Main(context.Background(), args, &Env{Out: &out, Err: &errs}); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errs.String())
	}
	if oursDeleted() != 1 || theirsDeleted() != 0 {
		t.Fatalf("deleted %d of the run's and %d of another's", oursDeleted(), theirsDeleted())
	}
	for _, want := range []string{
		"sourceApi: gave back the Lease kube-system/yoink-switchover of sw-20261214t033537z-da1c unknown, renewed 2026-12-14T03:35:37Z",
		"targetApi: left the Lease kube-system/yoink-switchover alone: sw-2 another person holds it",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in\n%s", want, out.String())
		}
	}
}

// release-lease takes either a run's directory (--in, with its plan) or a run's ID with the clusters' keys (--run).
func TestReleaseLeaseNeedsARunDirectoryOrARunID(t *testing.T) {
	for _, args := range [][]string{
		{"switchover", "release-lease", "--bind", "sourceApi=/nowhere"},
		{"switchover", "release-lease", "--run", "sw-1"},
		{"switchover", "release-lease", "--run", "sw-1", "--in", "/nowhere", "--bind", "sourceApi=/nowhere"},
	} {
		var out, errs bytes.Buffer
		if code := Main(context.Background(), args, &Env{Out: &out, Err: &errs}); code != 2 {
			t.Fatalf("%v: exit %d\n%s%s", args, code, out.String(), errs.String())
		}
	}
}
