package switchover

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Release deletes the Lease only while this run holds it: a Lease another run holds is never touched.
func TestALeaseIsReleasedOnlyByTheRunThatHoldsIt(t *testing.T) {
	for _, tc := range []struct {
		holder  string
		deleted bool
	}{{"sw-1 a person", true}, {"sw-2 another person", false}} {
		t.Run(tc.holder, func(t *testing.T) {
			var mu sync.Mutex
			var deletes []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/apis/coordination.k8s.io/v1/namespaces/kube-system/leases/"+LeaseName {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					_ = json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "coordination.k8s.io/v1", "kind": "Lease",
						"metadata": map[string]any{"name": LeaseName, "namespace": "kube-system", "uid": "u-1"},
						"spec":     map[string]any{"holderIdentity": tc.holder},
					})
				case http.MethodDelete:
					mu.Lock()
					deletes = append(deletes, r.URL.Path)
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": "v1", "kind": "Status", "status": "Success"})
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer srv.Close()
			keys := t.TempDir()
			if err := os.WriteFile(filepath.Join(keys, "server"), []byte(srv.URL), 0o600); err != nil {
				t.Fatal(err)
			}
			l := KubernetesLease{Namespace: "kube-system", Now: time.Now}
			if err := l.Release(context.Background(), keys, "sw-1"); err != nil {
				t.Fatal(err)
			}
			if got := len(deletes) == 1; got != tc.deleted {
				t.Fatalf("held by %q: deleted %v", tc.holder, deletes)
			}
		})
	}
}
