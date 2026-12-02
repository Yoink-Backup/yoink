package runtimebundle_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle/bundletest"
)

// assemble builds a bundle of two images, one of them listed twice, and the binary.
func assemble(t *testing.T) (string, string, runtimebundle.Bundle) {
	t.Helper()
	dir := t.TempDir()
	a, da := bundletest.Image(t, "layer a")
	b, db := bundletest.Image(t, "layer b")
	var images []runtimebundle.BundleImage
	for _, in := range []struct{ layout, digest string }{{a, da}, {b, db}, {a, da}} {
		image, err := runtimebundle.AddImage(t.Context(), dir, in.layout, in.digest, "linux/amd64", "registry.example/library/"+filepath.Base(in.layout))
		if err != nil {
			t.Fatal(err)
		}
		images = append(images, image)
	}
	binary, err := runtimebundle.AddBinary(dir, bundletest.Binary(t, "the program"), "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	bundle := runtimebundle.Bundle{Version: 1, Cluster: "staging", Created: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), Binary: binary, Images: images}
	digest, err := runtimebundle.Write(dir, bundle)
	if err != nil {
		t.Fatal(err)
	}
	return dir, digest, bundle
}

func TestABundleHoldsEveryImageOnceAndTheBinary(t *testing.T) {
	dir, digest, _ := assemble(t)
	b, got, err := runtimebundle.VerifyBundle(t.Context(), dir, digest)
	if err != nil || got != digest {
		t.Fatalf("runtimebundle.VerifyBundle = %s, %v", got, err)
	}
	if len(b.Images) != 2 || b.Images[0].Digest > b.Images[1].Digest {
		t.Fatalf("images = %+v, want two, sorted", b.Images)
	}
	if b.Binary.Size != int64(len("the program")) || b.Binary.Digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("the program"))) {
		t.Fatalf("binary = %+v", b.Binary)
	}
	// the index lists each image with its platform and ref, so stage-runtime and replay read the layout as any other
	var index struct {
		Manifests []struct {
			Digest      string
			Platform    struct{ OS, Architecture string }
			Annotations map[string]string
		}
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "index.json"))
	if err := json.Unmarshal(raw, &index); err != nil || len(index.Manifests) != 2 {
		t.Fatalf("index.json = %s, %v", raw, err)
	}
	for _, m := range index.Manifests {
		if m.Platform.OS != "linux" || m.Platform.Architecture != "amd64" || !strings.HasSuffix(m.Annotations["org.opencontainers.image.ref.name"], "@"+m.Digest) {
			t.Fatalf("index entry %+v", m)
		}
		if _, err := runtimebundle.Verify(t.Context(), dir, m.Digest, "linux/amd64"); err != nil {
			t.Fatalf("runtimebundle.Verify(%s) = %v", m.Digest, err)
		}
	}
}

func TestWritingTheSameBundleTwiceProducesTheSameRecord(t *testing.T) {
	_, want, bundle := assemble(t)
	got, err := runtimebundle.Write(t.TempDir(), bundle)
	if err != nil || got != want {
		t.Fatalf("second write = %q, %v; want %q", got, err, want)
	}
}

func TestABundleRefusesAnotherRecordAndChangedBytes(t *testing.T) {
	dir, digest, b := assemble(t)
	if _, _, err := runtimebundle.VerifyBundle(t.Context(), dir, "sha256:"+strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "not the recorded") {
		t.Fatalf("runtimebundle.VerifyBundle with another record = %v", err)
	}
	binary := filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(b.Binary.Digest, "sha256:"))
	if err := os.WriteFile(binary, []byte("the PROGRAM"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtimebundle.VerifyBundle(t.Context(), dir, digest); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("runtimebundle.VerifyBundle with a changed binary = %v", err)
	}
}

func TestABundleMissingAnImageLayerFails(t *testing.T) {
	dir, digest, b := assemble(t)
	blobs, err := runtimebundle.ImageBlobs(t.Context(), dir, b.Images[0].Digest, "linux/amd64")
	if err != nil || len(blobs) != 3 || blobs[2].Digest != b.Images[0].Digest {
		t.Fatalf("runtimebundle.ImageBlobs = %+v, %v: want config, layer, manifest last", blobs, err)
	}
	if err := os.Remove(filepath.Join(dir, "blobs", "sha256", strings.TrimPrefix(blobs[1].Digest, "sha256:"))); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtimebundle.VerifyBundle(t.Context(), dir, digest); err == nil || !strings.Contains(err.Error(), "layer 0") {
		t.Fatalf("runtimebundle.VerifyBundle without a layer = %v", err)
	}
}

func TestANewerBundleFormatIsReadAndFlagged(t *testing.T) {
	raw := []byte(`{"version":2,"cluster":"staging","created":"2026-11-30T12:00:00Z","binary":{"platform":"linux/amd64","digest":"sha256:` +
		strings.Repeat("a", 64) + `","size":1},"images":[],"signatures":["later"]}`)
	b, _, err := runtimebundle.ReadBundle(raw, "")
	if err != nil || !b.Newer() {
		t.Fatalf("runtimebundle.ReadBundle(newer) = %+v, %v: want it read and flagged", b, err)
	}
	if _, _, err := runtimebundle.ReadBundle([]byte(strings.Replace(string(raw), `"version":2`, `"version":1`, 1)), ""); err == nil {
		t.Fatal("format 1 with an unknown field was accepted")
	}
}
