package offline_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestOfflineArchiveRecallResumesAtSelectedSiteAndRejectsUntrustedChanges(t *testing.T) {
	files := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		p := filepath.Join(files, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	signer := func(name string) (string, func(string, any) string) {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		key := write(name+".pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
		return key, func(purpose string, value any) string {
			t.Helper()
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			pae := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(purpose), purpose, len(raw))
			sig := ed25519.Sign(priv, append(pae, raw...))
			b, err := json.Marshal(map[string]any{"payloadType": purpose, "payload": base64.StdEncoding.EncodeToString(raw), "signatures": []map[string]string{{"sig": base64.StdEncoding.EncodeToString(sig)}}})
			if err != nil {
				t.Fatal(err)
			}
			return write(name+".dsse", b)
		}
	}
	now := time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC)
	const version = "older/signed+id"
	const object = "/recovery/retained/one"
	header := ""
	heads, posts, credentials := 0, 0, 0
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != object || r.URL.Query().Get("versionId") != version {
			t.Errorf("unexpected object %s", r.URL)
		}
		w.Header().Set(s3.HeaderVersionID, version)
		w.Header().Set("x-amz-storage-class", "GLACIER")
		if header != "" {
			w.Header().Set("x-amz-restore", header)
		}
		switch r.Method {
		case http.MethodHead:
			heads++
		case http.MethodPost:
			posts++
			header = `ongoing-request="true"`
			w.WriteHeader(202)
		default:
			t.Errorf("unexpected %s", r.Method)
		}
	}))
	defer storage.Close()
	var out, diagnostics bytes.Buffer
	env := &offline.Env{Now: func() time.Time { return now }, Out: &out, Err: &diagnostics, Getenv: func(name string) string { credentials++; return "fixture" }, Open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
		a, err := s3.ParseAddress(spec.Endpoint, spec.PathStyle)
		if err != nil {
			return nil, err
		}
		c := s3.New(spec.Region, a.Bucket, creds)
		c.HTTP = storage.Client()
		c.Now = func() time.Time { return now }
		return c.Bucket(spec.Bucket), nil
	}}
	invKey, inventory := signer("inventory")
	scopeKey, scope := signer("scope")
	inv := inventory("application/vnd.yoink.recovery-inventory.v1+json", map[string]any{"version": 1, "issuedAt": now, "sites": []map[string]any{{"id": "archive", "state": "active", "store": map[string]any{"version": 1, "endpoint": storage.URL, "region": "example", "bucket": "recovery", "addressing": "path", "credentialProfile": "ARCHIVE"}}}})
	versions := []byte(`[{"key":"retained/one","versionID":"older/signed+id"}]`)
	objects := write("versions.json", versions)
	point := "sha256:" + strings.Repeat("a", 64)
	receipt := map[string]any{"version": 1, "pointDigest": point, "site": "archive", "region": "example", "bucketURL": storage.URL + "/recovery", "maxDays": 2, "requestBefore": now.Add(time.Hour), "objectsSize": len(versions), "objectsSHA256": fmt.Sprintf("sha256:%x", sha256.Sum256(versions))}
	const purpose = "application/vnd.yoink.archive-recall.v1+json"
	envelope := scope(purpose, receipt)
	args := []string{"archive-recall", "--inventory", inv, "--inventory-key", invKey, "--data-site", "archive", "--receipt", envelope, "--recall-key", scopeKey, "--objects", objects, "--point-digest", point}
	check := func(want int, state string, extra ...string) {
		t.Helper()
		out.Reset()
		diagnostics.Reset()
		if code := offline.Main(t.Context(), append(append([]string(nil), args...), extra...), env); code != want || state != "" && !strings.Contains(out.String(), `"state":"`+state+`"`) {
			t.Fatalf("exit %d output %s error %s", code, out.String(), diagnostics.String())
		}
	}
	check(1, "archived")
	if posts != 0 {
		t.Fatal("read-only observation recalled data")
	}
	check(1, "pending", "--request-days", "2")
	check(1, "pending", "--request-days", "2")
	header = `ongoing-request="false", expiry-date="Sun, 05 Jul 2026 00:00:00 GMT"`
	check(0, "available", "--request-days", "2")
	if heads != 4 || posts != 1 {
		t.Fatalf("heads %d, posts %d", heads, posts)
	}
	beforeCreds := credentials
	check(1, "", "--request-days", "3")
	write("versions.json", bytes.Replace(versions, []byte("one"), []byte("two"), 1))
	check(1, "", "--request-days", "1")
	write("versions.json", versions)
	check(1, "", "--point-digest", "sha256:"+strings.Repeat("b", 64))
	now = now.Add(2 * time.Hour)
	check(1, "", "--request-days", "1")
	scope("application/vnd.yoink.recovery-asset.v1+json", receipt)
	check(1, "")
	if credentials != beforeCreds || posts != 1 || heads != 4 {
		t.Fatal("invalid authorization accessed the store")
	}
}
