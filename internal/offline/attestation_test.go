package offline_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestAttestedOfflineRestoreAuthenticatesBeforeStoreAccessAndFindsHiddenVersions(t *testing.T) {
	f := setup(t)
	const run = "20261123t040000z"
	const bucket = "repo-region-b"
	key, _ := ds.ObjectKey(run, repository.ManifestName)
	raw := f.srv.Object(bucket, key).Body
	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	root, statement := filepath.Join(dir, "root.pem"), filepath.Join(dir, "point.json")
	if err := os.WriteFile(root, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"version": 1, "dataSet": ds, "run": run, "manifestSize": len(raw), "manifestSHA256": store.Checksum(raw)})
	if err != nil {
		t.Fatal(err)
	}
	const purpose = "application/vnd.yoink.repository-point.v1+json"
	sign := func(valid bool) {
		msg := fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(purpose), purpose, len(payload))
		sig := ed25519.Sign(priv, append(msg, payload...))
		if !valid {
			sig[0] ^= 1
		}
		env := map[string]any{"payloadType": purpose, "payload": base64.StdEncoding.EncodeToString(payload), "signatures": []map[string]string{{"sig": base64.StdEncoding.EncodeToString(sig)}}}
		data, _ := json.Marshal(env)
		if err := os.WriteFile(statement, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	dst := t.TempDir()
	args := []string{"restore", ds.String(), "--point", statement, "--point-key", root, "--bucket", "region-a/repo-region-a", "--bucket", "region-b/repo-region-b", "--to", dst}
	getenv := f.env.Getenv
	reads := 0
	f.env.Getenv = func(k string) string { reads++; return getenv(k) }
	sign(false)
	if code := offline.Main(t.Context(), withStores(args), f.env); code == 0 || reads != 0 {
		t.Fatalf("forged point: exit %d, credential reads %d", code, reads)
	}
	sign(true)
	bad := append([]string(nil), args...)
	bad[1] = "other/name"
	if code := offline.Main(t.Context(), withStores(bad), f.env); code == 0 || reads != 0 {
		t.Fatalf("wrong dataset: exit %d, credential reads %d", code, reads)
	}
	if code := offline.Main(t.Context(), withStores(append(args, "--run", "20261124t040000z")), f.env); code == 0 || reads != 0 {
		t.Fatalf("conflicting run: exit %d, credential reads %d", code, reads)
	}
	for _, b := range f.srv.Buckets {
		b.Policy["restore"] = append(b.Policy["restore"], s3test.ListVersions, s3test.GetVersion)
	}
	part, _ := ds.ObjectKey(run, repository.PartName(0))
	f.srv.Delete(bucket, key)
	// Keep this part only at the other site. No one site has the entire attested backup.
	data := bytes.Clone(f.srv.Object(bucket, part).Body)
	f.srv.Store("repo-region-a", part, data, f.env.Now(), nil)
	f.srv.Delete("repo-region-a", part)
	f.srv.Object(bucket, part).Body = []byte("unreadable")
	f.srv.Delete(bucket, part)
	// The other site's separately produced manifest is valid JSON but has different ciphertext hashes.
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 0 {
		t.Fatalf("hidden attested point: exit %d: %s", code, f.errOut)
	}
	got, err := os.ReadFile(filepath.Join(dst, "steel-web-app-web-app-postgresql-"+run+".tar"))
	if err != nil || !bytes.Equal(got, f.plain) {
		t.Fatalf("wrong recovered payload: %v", err)
	}
}
