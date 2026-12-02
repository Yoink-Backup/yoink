// Package bundletest writes the OCI images and binaries the tests of recovery bundles assemble.
package bundletest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Image writes a one-layer OCI image for linux/amd64 whose layer holds layer into a new layout, and returns the
// layout and its manifest's digest.
func Image(t testing.TB, layer string) (string, string) {
	t.Helper()
	return image(t, layer, true)
}

// ImageWithoutMediaType writes an image whose manifest omits its optional mediaType field.
func ImageWithoutMediaType(t testing.TB, layer string) (string, string) {
	t.Helper()
	return image(t, layer, false)
}

func image(t testing.TB, layer string, explicitMediaType bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		t.Fatal(err)
	}
	pack := func(body []byte, media string) map[string]any {
		sum := fmt.Sprintf("%x", sha256.Sum256(body))
		if err := os.WriteFile(filepath.Join(blobs, sum), body, 0600); err != nil {
			t.Fatal(err)
		}
		return map[string]any{"digest": "sha256:" + sum, "size": len(body), "mediaType": media}
	}
	body := []byte(layer)
	l := pack(body, "application/vnd.oci.image.layer.v1.tar")
	cfg, _ := json.Marshal(map[string]any{"os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{fmt.Sprintf("sha256:%x", sha256.Sum256(body))}}})
	c := pack(cfg, "application/vnd.oci.image.config.v1+json")
	manifest := "application/vnd.oci.image.manifest.v1+json"
	doc := map[string]any{"schemaVersion": 2, "config": c, "layers": []any{l}}
	if explicitMediaType {
		doc["mediaType"] = manifest
	}
	raw, _ := json.Marshal(doc)
	m := pack(raw, manifest)
	if err := os.WriteFile(filepath.Join(dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, m["digest"].(string)
}

// Binary writes an executable file of content and returns its path.
func Binary(t testing.TB, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "yoink")
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}
