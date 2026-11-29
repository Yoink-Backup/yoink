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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
)

func TestOfflineAssetApproval(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	newIssuer := func(name string) (ed25519.PrivateKey, string) {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := x509.MarshalPKIXPublicKey(pub)
		if err != nil {
			t.Fatal(err)
		}
		return priv, file(name, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: encoded}))
	}
	priv, trusted := newIssuer("current.pem")
	_, old := newIssuer("previous.pem")
	asset := []byte("fixture boot asset")
	path := file("asset", asset)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(asset))
	payload := fmt.Sprintf(`{"role":"launcher","platform":"linux/amd64","digest":%q,"size":%d}`, digest, len(asset))
	const purpose = "application/vnd.yoink.recovery-asset.v1+json"
	msg := fmt.Sprintf("DSSEv1 %d %s %d %s", len(purpose), purpose, len(payload), payload)
	signature := base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(msg)))
	envelope := func(typ, contents string) string {
		raw, err := json.Marshal(map[string]any{"payloadType": typ, "payload": base64.StdEncoding.EncodeToString([]byte(contents)), "signatures": []map[string]string{{"sig": signature}}})
		if err != nil {
			t.Fatal(err)
		}
		return file("approval.json", raw)
	}
	approval := envelope(purpose, payload)
	check := func(role, platform, key string, want int, fragment string) {
		t.Helper()
		var out, errs bytes.Buffer
		e := &offline.Env{Out: &out, Err: &errs}
		code := offline.Main(t.Context(), []string{"verify-asset", "--asset", path, "--approval", approval, "--role", role, "--platform", platform, "--trusted-key", old, "--trusted-key", key}, e)
		if code != want || !strings.Contains(out.String()+errs.String(), fragment) {
			t.Fatalf("got %d: %s%s", code, out.String(), errs.String())
		}
	}
	check("launcher", "linux/amd64", trusted, 0, digest)
	check("launcher", "linux/amd64", old, 1, "signature")
	check("kernel", "linux/amd64", trusted, 1, "role")
	check("launcher", "linux/arm64", trusted, 1, "platform")
	file("asset", bytes.Repeat([]byte{'x'}, len(asset)))
	check("launcher", "linux/amd64", trusted, 1, "digest")
	file("asset", asset)
	envelope(purpose, strings.Replace(payload, "launcher", "kernel", 1))
	check("kernel", "linux/amd64", trusted, 1, "signature")
	envelope("application/vnd.yoink.site-evidence.v1+json", payload)
	check("launcher", "linux/amd64", trusted, 1, "purpose")
}
