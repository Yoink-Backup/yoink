package offline_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestOfflineGenericStoreUsesItsOwnEndpointAndCredentialBinding(t *testing.T) {
	var seen int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/archive/" || !strings.Contains(r.Header.Get("Authorization"), "Credential=test-reader/") || !strings.Contains(r.Header.Get("Authorization"), "/test-region/s3/aws4_request") {
			t.Errorf("incorrect bucket path, signing region or identity")
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		seen++
		fmt.Fprint(w, "<ListBucketResult/>")
	}))
	defer srv.Close()
	var out, errs bytes.Buffer
	env := &offline.Env{Now: time.Now, Out: &out, Err: &errs, Getenv: func(name string) string {
		return map[string]string{"YOINK_STORE_DR_ACCESS_KEY": "test-reader", "YOINK_STORE_DR_SECRET_KEY": "one-use"}[name]
	}, Client: func(region string, endpoint func(string) string, c store.Credentials) *s3.Client {
		client := s3.New(region, endpoint, c)
		client.HTTP = srv.Client()
		return client
	}}
	path := filepath.Join(t.TempDir(), "store.json")
	run := func(endpoint string, want int) {
		t.Helper()
		data := fmt.Sprintf(`{"version":1,"endpoint":%q,"region":"test-region","bucket":"archive","addressing":"path","credentialProfile":"DR"}`, endpoint)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		code := offline.Main(t.Context(), []string{"status", "--store", path}, env)
		if code != want {
			t.Fatalf("exit %d, expected %d: %s", code, want, errs.String())
		}
	}
	run(srv.URL, 0)
	run(strings.Replace(srv.URL, "https:", "http:", 1), 2)
	run(srv.URL+"/wrong", 2)
	run(srv.URL+"?x=1", 2)
	if seen != 1 {
		t.Fatalf("got %d requests", seen)
	}
}
