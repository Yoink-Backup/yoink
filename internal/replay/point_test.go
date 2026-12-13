package replay

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A point's directory artifact stays in the point's tar like any streamed artifact, and a step that reads it gets its
// read-back, assembled from the tar's entries below the directory, as a Restore's stream server serves it.
func TestAReplayReadsADirectoryArtifactAsItsReadBackFromThePointsTar(t *testing.T) {
	catalog := []byte(`{"version":1,"procedure":{"spec":{"artifacts":{"repository":{"path":"/point/repository","directory":true}},` +
		`"actions":{"capture":[{"exec":["capture"],"stdout":{"artifact":"repository"}}]}}}}`)
	bodies := map[string]string{"objects/b": "bee", "index.json": "{}"}
	var files []dirtar.File
	for p, b := range bodies {
		files = append(files, dirtar.File{Path: p, Size: int64(len(b)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(b)))})
	}
	evidence, _ := json.Marshal([]procedure.Input{{Path: "/point/repository", Bytes: dirtar.Size(files), Digest: dirtar.ListingDigest(files), Directory: true}})
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	entry := func(name string, body []byte) {
		if err := w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(body)), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(body)
	}
	entry(repository.CatalogName, catalog)
	for p, body := range bodies {
		entry("point/repository/"+p, []byte(body))
	}
	entry(repository.EvidenceName, evidence)
	_ = w.Close()
	name := filepath.Join(t.TempDir(), "point.tar")
	if err := os.WriteFile(name, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	pointDir, metaDir := t.TempDir(), t.TempDir()
	dir, _ := os.OpenRoot(pointDir)
	meta, _ := os.OpenRoot(metaDir)
	p, err := loadPoint(name, dir, meta, map[string]string{"catalog": repository.Digest(catalog)})
	if err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(pointDir); len(left) != 0 {
		t.Errorf("the directory's files went to the replay's point: %v", left)
	}
	r, err := p.artifact(name, "/point/repository")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, _ := io.ReadAll(r)
	var want bytes.Buffer
	_ = dirtar.Write(&want, files, func(f dirtar.File, w io.Writer) error { _, err := io.WriteString(w, bodies[f.Path]); return err })
	if !bytes.Equal(got, want.Bytes()) {
		t.Errorf("the read-back differs: %q", got)
	}
}
