package archive_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The kinds' OpenAPI schemas are generated from their Go types (doc.go's go:generate); a type changed without
// regenerating them would serve another schema than the API's.
func TestTheGeneratedSchemasAreCurrent(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("go", "tool", "openapi-gen", "--output-dir", dir, "--output-pkg", "github.com/Yoink-Backup/yoink/internal/archive/openapi",
		"--output-file", "openapi.go", "--go-header-file", os.DevNull, "--report-filename", os.DevNull,
		"github.com/Yoink-Backup/yoink/internal/archive", "k8s.io/apimachinery/pkg/apis/meta/v1", "k8s.io/apimachinery/pkg/runtime", "k8s.io/apimachinery/pkg/version")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openapi-gen: %v\n%s", err, out)
	}
	want, err := os.ReadFile(filepath.Join(dir, "openapi.go"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join("openapi", "openapi.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("internal/archive/openapi is stale: run go generate ./internal/archive")
	}
}
