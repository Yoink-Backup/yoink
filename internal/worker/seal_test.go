package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// captured holds the procedure runs that finished their capture, by namespace/dataSet/backup.
type captured map[string]bool

func (c captured) Sealable(_ context.Context, namespace, dataSet, backup string) error {
	found := c[namespace+"/"+dataSet+"/"+backup]
	for k := range c {
		found = found || (backup == "" && strings.HasPrefix(k, namespace+"/"+dataSet+"/"))
	}
	if !found {
		return errors.New("no captured run")
	}
	return nil
}

func sealPlatform(t *testing.T) (*platform, string) {
	t.Helper()
	p := start(t)
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "web-app-worker": "web-app/backup-worker"}
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true}
	point := t.TempDir()
	if err := os.WriteFile(filepath.Join(point, "database.dump"), bytes.Repeat([]byte("PGDMP"), 700), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(point, "meta"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(point, "meta", "database.json"), []byte(`{"serverMajor":"17"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return p, point
}

func evidenceOf(t *testing.T, point, rel string) procedure.Input {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(point, rel))
	if err != nil {
		t.Fatal(err)
	}
	return procedure.Input{Path: "/point/" + rel, Bytes: int64(len(b)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(b))}
}

func TestASealWritesTheCapturedPointWithItsCatalogAndEvidence(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	job.DataSet = "orders"
	in := worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")},
	}
	sealed, err := job.Seal(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	backups := repository.Catalog(objects(p.srv, siteABackups))[repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}]
	if len(backups) != 1 || backups[0].Run != sealed.Run {
		t.Fatalf("want one sealed run %s, got %+v", sealed.Run, backups)
	}
	m, err := repository.ReadManifest(p.srv.Object(siteABackups, backups[0].Dir+"manifest.json").Body)
	if err != nil {
		t.Fatal(err)
	}
	manifest := p.srv.Object(siteABackups, backups[0].Dir+"manifest.json").Body
	if sealed.Point != fmt.Sprintf("sha256:%x", sha256.Sum256(manifest)) {
		t.Fatalf("the point's ID is its manifest's SHA-256, got %s", sealed.Point)
	}
	if c := p.srv.Object(siteABackups, backups[0].Dir+repository.CatalogName); c == nil || string(c.Body) != string(in.Catalog) {
		t.Fatal("the frozen catalog must lie readable beside the manifest, for restores that cannot decrypt")
	}
	clear := p.srv.Object(siteABackups, backups[0].Dir+repository.EvidenceName)
	if clear == nil || m.Checks["evidence"] != fmt.Sprintf("sha256:%x", sha256.Sum256(clear.Body)) {
		t.Fatal("the file list must lie readable beside the manifest, which vouches for it")
	}
	if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive || m.Checks["catalog"] != fmt.Sprintf("sha256:%x", sha256.Sum256(in.Catalog)) || m.Checks["files"] != "2" {
		t.Fatalf("manifest %+v", m)
	}
	get := func(_ context.Context, name string) ([]byte, error) {
		return p.srv.Object(siteABackups, backups[0].Dir+name).Body, nil
	}
	var out bytes.Buffer
	if err := repository.Fetch(context.Background(), get, m, &out, p.escrow); err != nil {
		t.Fatalf("the escrow key does not read the point back: %v", err)
	}
	files := map[string][]byte{}
	r := tar.NewReader(&out)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		files[h.Name] = b
	}
	// the files lie as chunks in the objects repository: the archive holds their index, never their bytes
	if files["point/database.dump"] != nil || string(files["catalog.json"]) != `{"version":1,"procedure":{"spec":{}}}` || files["evidence.json"] == nil || files[repository.ChunkIndexEntry] == nil {
		t.Fatalf("point archive holds %v", keys(files))
	}
	if m.Checks[repository.ChunksCheck] != repository.Digest(files[repository.ChunkIndexEntry]) || len(m.References) != 2 || m.Checks["compression"] != "zstd:3" {
		t.Fatalf("the manifest does not vouch for the chunks: %+v", m)
	}
	// every file of the point has evidence, also one no step reported: a restore step may read any of them
	var evidence []procedure.Input
	if err := json.Unmarshal(files["evidence.json"], &evidence); err != nil {
		t.Fatal(err)
	}
	recorded := map[string]procedure.Input{}
	for _, e := range evidence {
		recorded[e.Path] = e
	}
	meta, _ := os.ReadFile(filepath.Join(point, "meta", "database.json"))
	if e := recorded["/point/meta/database.json"]; e.Bytes != int64(len(meta)) || e.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256(meta)) || len(recorded) != 2 {
		t.Fatalf("evidence %+v", evidence)
	}
}

func TestASealRefusesAPointThatDiffersFromItsStepEvidence(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	job.DataSet = "orders"
	e := evidenceOf(t, point, "database.dump")
	e.Digest = "sha256:" + fmt.Sprintf("%064x", 1)
	_, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{}`), Evidence: []procedure.Input{e}})
	if err == nil {
		t.Fatal("sealed a point whose file differs from what its step reported")
	}
	for _, k := range p.srv.Keys(siteABackups) {
		if filepath.Base(k) == repository.ManifestName {
			t.Fatal("a refused point must leave no manifest")
		}
	}
}

func TestOnlyTheSealAccountSealsOnlyACapturedRun(t *testing.T) {
	p, _ := sealPlatform(t)
	for _, tc := range []struct{ token, dataSet, kind, backup string }{
		{"web-app-worker", "orders", repository.KindProcedure, "orders-20261127t1200z"}, // a legacy worker
		{"web-app-seal", "orders", repository.KindProcedure, "orders-20261127t1800z"},   // a run that did not capture
		{"web-app-seal", "web-app-postgresql", "postgres", ""},                          // a legacy store
	} {
		code, body := call(t, p, tc.token, "/v1/begin", map[string]string{"dataSet": tc.dataSet, "dataSetKind": tc.kind, "backup": tc.backup})
		if code == http.StatusOK {
			t.Fatalf("%s began %s/%s: %s", tc.token, tc.dataSet, tc.backup, body)
		}
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A seal sends an upload only the checksums its backend verifies: an S3 store verifies the SHA-256, and an MD5 of each
// sealed chunk took about 5 % of a capture's CPU.
func TestASealAsksNoMD5OfABackendThatVerifiesTheSHA256(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	in := worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")},
	}
	if _, err := job.Seal(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	p.grantMu.Lock()
	defer p.grantMu.Unlock()
	if p.uploads == 0 || p.uploadMD5s != 0 {
		t.Fatalf("%d of %d uploads carried an MD5", p.uploadMD5s, p.uploads)
	}
}

// firstStanza is an identity that unwraps only an age file's first stanza.
type firstStanza struct{ id *age.X25519Identity }

func (f firstStanza) Unwrap(stanzas []*age.Stanza) ([]byte, error) { return f.id.Unwrap(stanzas[:1]) }

// Every object a seal stores is encrypted to the namespace's key first and the escrow key after it: a restore opens
// each chunk with the namespace's key, and age tries a file's stanzas in order, one X25519 exchange each, so an escrow
// stanza ahead of it doubled the exchanges of every chunk served.
func TestASealEncryptsToTheNamespacesKeyFirst(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	in := worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")},
	}
	if _, err := job.Seal(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	id, err := repository.NamespaceIdentity([]byte(base64.RawURLEncoding.EncodeToString(p.master)), "steel", "web-app")
	if err != nil {
		t.Fatal(err)
	}
	opened := 0
	for _, bucket := range []string{siteAObjects, siteABackups} {
		for _, k := range p.srv.Keys(bucket) {
			if !strings.HasSuffix(k, ".age") {
				continue
			}
			if _, err := repository.Open(p.srv.Object(bucket, k).Body, firstStanza{id}); err != nil {
				t.Fatalf("%s does not open with the namespace's key at its first stanza: %v", k, err)
			}
			if _, err := repository.Open(p.srv.Object(bucket, k).Body, p.escrow); err != nil {
				t.Fatalf("%s does not open with the escrow key: %v", k, err)
			}
			opened++
		}
	}
	if opened == 0 {
		t.Fatal("the seal stored no encrypted object")
	}
}
