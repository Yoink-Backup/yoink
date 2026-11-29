package offline_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
)

func fixtureRuntime(t *testing.T) (dir, manifestDigest, layerDigest string) {
	t.Helper()
	return fixtureRuntimeMedia(t, "application/vnd.oci.image.manifest.v1+json", "application/vnd.oci.image.config.v1+json", "application/vnd.oci.image.layer.v1.tar")
}

func fixtureRuntimeMedia(t *testing.T, manifestType, configType, layerType string) (dir, manifestDigest, layerDigest string) {
	t.Helper()
	dir = t.TempDir()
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
	layerBody := []byte("fixture layer contents")
	diffID := fmt.Sprintf("sha256:%x", sha256.Sum256(layerBody))
	if strings.HasSuffix(layerType, "gzip") {
		var compressed bytes.Buffer
		w := gzip.NewWriter(&compressed)
		if _, err := w.Write(layerBody); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		layerBody = compressed.Bytes()
	}
	layer := pack(layerBody, layerType)
	cfg, _ := json.Marshal(map[string]any{"os": "linux", "architecture": "amd64", "rootfs": map[string]any{"type": "layers", "diff_ids": []string{diffID}}})
	config := pack(cfg, configType)
	raw, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": manifestType, "config": config, "layers": []any{layer}})
	manifest := pack(raw, manifestType)
	if err := os.WriteFile(filepath.Join(dir, "oci-layout"), []byte(`{"imageLayoutVersion":"1.0.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	return dir, manifest["digest"].(string), layer["digest"].(string)
}

func TestVerifyPinnedRuntimeOffline(t *testing.T) {
	dir, manifestDigest, layerDigest := fixtureRuntime(t)
	blobs := filepath.Join(dir, "blobs", "sha256")
	check := func(platform string, code int, want string) {
		t.Helper()
		var out, errs bytes.Buffer
		e := &offline.Env{Out: &out, Err: &errs} // No storage client, environment lookup or credential prompt.
		got := offline.Main(t.Context(), []string{"verify-runtime", "--layout", dir, "--digest", manifestDigest, "--platform", platform}, e)
		if got != code || !strings.Contains(out.String()+errs.String(), want) {
			t.Fatalf("code=%d stdout=%s stderr=%s", got, &out, &errs)
		}
	}
	parent := t.TempDir()
	stage := func(layouts ...string) (string, int, string) {
		t.Helper()
		args := []string{"stage-runtime", "--stage-in", parent, "--platform", "linux/amd64", "--digest", manifestDigest}
		for _, layout := range layouts {
			args = append(args, "--layout", layout)
		}
		var out, errs bytes.Buffer
		code := offline.Main(t.Context(), args, &offline.Env{Out: &out, Err: &errs})
		return strings.TrimSpace(out.String()), code, errs.String()
	}
	absent := filepath.Join(parent, "unavailable")
	staged, code, diag := stage(absent, dir, "must-not-be-opened")
	if code != 0 || !strings.Contains(diag, "source 1") || strings.Contains(diag, "must-not-be-opened") {
		t.Fatalf("staging ordered sources: %d %s %s", code, staged, diag)
	}
	index, err := os.ReadFile(filepath.Join(staged, "index.json"))
	if err != nil || !strings.Contains(string(index), manifestDigest) {
		t.Fatalf("staged layout index: %s %v", index, err)
	}
	check("linux/amd64", 0, manifestDigest)
	check("linux/arm64", 1, "platform")
	file := filepath.Join(blobs, strings.TrimPrefix(layerDigest, "sha256:"))
	if err := os.WriteFile(file, bytes.Repeat([]byte{'x'}, len("fixture layer contents")), 0600); err != nil {
		t.Fatal(err)
	}
	check("linux/amd64", 1, "digest")
	// The staged bytes must survive a later change to the original media.
	var out, errs bytes.Buffer
	code = offline.Main(t.Context(), []string{"verify-runtime", "--layout", staged, "--platform", "linux/amd64", "--digest", manifestDigest}, &offline.Env{Out: &out, Err: &errs})
	if code != 0 {
		t.Fatalf("staged runtime depends on changed source: %s", &errs)
	}
	if unused, code, diag := stage(dir, absent); code == 0 || unused != "" || !strings.Contains(diag, "digest") {
		t.Fatalf("accepted corrupt or missing media: %s %d %s", unused, code, diag)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(staged) {
		t.Fatalf("failed staging left partial content: %v %v", entries, err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	check("linux/amd64", 1, "layer")
}

func TestStageDockerRegistryManifest(t *testing.T) {
	const manifestType = "application/vnd.docker.distribution.manifest.v2+json"
	const configType = "application/vnd.docker.container.image.v1+json"
	for _, tc := range []struct {
		name, config, layer string
		valid               bool
	}{
		{"native", configType, "application/vnd.docker.image.rootfs.diff.tar.gzip", true},
		{"foreign layer", configType, "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip", false},
		{"inconsistent config", "application/vnd.oci.image.config.v1+json", "application/vnd.docker.image.rootfs.diff.tar.gzip", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, pin, _ := fixtureRuntimeMedia(t, manifestType, tc.config, tc.layer)
			var out, errs bytes.Buffer
			code := offline.Main(t.Context(), []string{"stage-runtime", "--layout", dir, "--stage-in", t.TempDir(), "--digest", pin, "--platform", "linux/amd64"}, &offline.Env{Out: &out, Err: &errs})
			if (code == 0) != tc.valid {
				t.Fatalf("status %d: %s", code, &errs)
			}
			if !tc.valid {
				return
			}
			body, err := os.ReadFile(filepath.Join(strings.TrimSpace(out.String()), "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			var index struct {
				Manifests []struct {
					Digest, MediaType string
					Size              int64
				}
			}
			if err := json.Unmarshal(body, &index); err != nil {
				t.Fatal(err)
			}
			if len(index.Manifests) != 1 || index.Manifests[0].Digest != pin || index.Manifests[0].MediaType != manifestType || index.Manifests[0].Size == 0 {
				t.Fatalf("incorrect index: %s", body)
			}
		})
	}
}

func TestDeclaredRuntimeTriesCompleteSourcesInOrder(t *testing.T) {
	good, pin, layer := fixtureRuntime(t)
	bad := t.TempDir()
	if err := os.CopyFS(bad, os.DirFS(good)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bad, "blobs", "sha256", strings.TrimPrefix(layer, "sha256:"))); err != nil {
		t.Fatal(err)
	}
	reg1, reg2 := "first.example/tools/python", "second.example/tools/python"
	src := func(reg string) map[string]any { return map[string]any{"registry": reg} }
	bundle := map[string]any{"recoveryBundle": true}
	for _, tc := range []struct {
		name    string
		sources []map[string]any
		media   []string
		want    []string
		ok      bool
	}{
		{"mirror", []map[string]any{src(reg1), src(reg2), bundle}, nil, []string{reg1, reg2}, true},
		{"bundle before mirror", []map[string]any{src(reg1), bundle, src(reg2)}, []string{bad, good}, []string{reg1}, true},
		{"incomplete", []map[string]any{src(reg1), bundle}, []string{bad}, []string{reg1}, false},
		{"invalid declaration", []map[string]any{src(reg2), src("https://unexpected.example/repo"), bundle}, nil, nil, false},
		{"no retained source", []map[string]any{src(reg2)}, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image := map[string]any{"platform": "linux/amd64", "digest": pin, "sources": tc.sources}
			// a runtime an earlier release froze names the group it had then
			raw, err := json.Marshal(map[string]any{"apiVersion": "backup.earlier.example/" + api.Version, "kind": "BackupRuntime", "metadata": map[string]any{"name": "tools", "namespace": "shop", "uid": "fixture", "generation": 2}, "spec": map[string]any{"image": image}})
			if err != nil {
				t.Fatal(err)
			}
			var seen []string
			pull := func(ctx context.Context, reg, digest, platform, out string) error {
				seen = append(seen, reg)
				if digest != pin || platform != "linux/amd64" {
					return errors.New("incorrect selection")
				}
				source := good
				if reg == reg1 {
					source = bad
				}
				return os.CopyFS(out, os.DirFS(source))
			}
			parent := t.TempDir()
			var diag bytes.Buffer
			path, err := runtimebundle.Materialize(t.Context(), raw, fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), "", tc.media, parent, time.Minute, pull, &diag)
			if (err == nil) != tc.ok || !slices.Equal(seen, tc.want) {
				t.Fatalf("path=%q err=%v sources=%v diagnostics=%s", path, err, seen, diag.String())
			}
			entries, err := os.ReadDir(parent)
			expectedLayouts := 0
			if tc.ok {
				expectedLayouts = 1
			}
			if err != nil || len(entries) != expectedLayouts {
				t.Fatalf("scratch after run: %v, %v", entries, err)
			}
			if tc.ok {
				if _, err := runtimebundle.Verify(t.Context(), path, pin, "linux/amd64"); err != nil {
					t.Fatal(err)
				}
			}
			seen = nil
			if _, err := runtimebundle.Materialize(t.Context(), raw, "sha256:"+strings.Repeat("0", 64), "", tc.media, parent, time.Minute, pull, &diag); err == nil || len(seen) != 0 {
				t.Fatal("contacted a registry or accepted an unpinned declaration")
			}
			// the same image as a tool of another runtime: materialized by the tool's name, from the tool's sources
			other := map[string]any{"platform": "linux/amd64", "digest": "sha256:" + strings.Repeat("9", 64), "sources": []map[string]any{src(reg2), bundle}}
			withTool, err := json.Marshal(map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": "BackupRuntime", "metadata": map[string]any{"name": "server", "namespace": "shop", "uid": "fixture", "generation": 1},
				"spec": map[string]any{"image": other, "tools": []any{map[string]any{"name": "python", "image": image, "from": "/usr/local", "mountPath": "/opt/python"}}}})
			if err != nil {
				t.Fatal(err)
			}
			toolParent := t.TempDir()
			seen = nil
			toolPath, err := runtimebundle.Materialize(t.Context(), withTool, fmt.Sprintf("sha256:%x", sha256.Sum256(withTool)), "python", tc.media, toolParent, time.Minute, pull, &diag)
			if (err == nil) != tc.ok || !slices.Equal(seen, tc.want) {
				t.Fatalf("tool: path=%q err=%v sources=%v", toolPath, err, seen)
			}
			if _, err := runtimebundle.Materialize(t.Context(), withTool, fmt.Sprintf("sha256:%x", sha256.Sum256(withTool)), "other", tc.media, toolParent, time.Minute, pull, &diag); err == nil {
				t.Fatal("materialized a tool the runtime does not declare")
			}
		})
	}
}

func TestOfflineArchiveContainsOnlyThePinnedRuntime(t *testing.T) {
	layout, pin, layer := fixtureRuntime(t)
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(layout, "unrelated"), []byte("unrelated"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"stage-runtime", "--format", "oci-archive", "--stage-in", parent, "--digest", pin, "--platform", "linux/amd64", "--layout", filepath.Join(parent, "missing"), "--layout", layout}
	var out, diag bytes.Buffer
	if code := offline.Main(t.Context(), args, &offline.Env{Out: &out, Err: &diag}); code != 0 {
		t.Fatalf("stage: %d %s", code, &diag)
	}
	dir := strings.TrimSpace(out.String())
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "image.tar" {
		t.Fatalf("unexpected outputs %v %v", entries, err)
	}
	f, err := os.Open(filepath.Join(dir, "image.tar"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	archive := tar.NewReader(f)
	seen := map[string]bool{}
	for {
		h, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if seen[h.Name] || h.Typeflag != tar.TypeReg {
			t.Fatalf("unexpected duplicate or entry type: %s", h.Name)
		}
		seen[h.Name] = true
		body, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "oci-layout":
			if !strings.Contains(string(body), "1.0.0") {
				t.Fatal("invalid layout version")
			}
		case "index.json":
			if !strings.Contains(string(body), pin) {
				t.Fatal("index lost the manifest reference")
			}
		default:
			if h.Name != fmt.Sprintf("blobs/sha256/%x", sha256.Sum256(body)) {
				t.Fatal("unexpected archive path or bytes", h.Name)
			}
		}
	}
	if len(seen) != 5 || !seen["blobs/sha256/"+strings.TrimPrefix(layer, "sha256:")] {
		t.Fatal(seen)
	}
	if err := os.WriteFile(filepath.Join(layout, "blobs", "sha256", strings.TrimPrefix(layer, "sha256:")), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := offline.Main(t.Context(), args, &offline.Env{Out: &out, Err: &diag}); code == 0 || out.Len() != 0 {
		t.Fatal(code, &out)
	}
	entries, err = os.ReadDir(parent)
	if err != nil || len(entries) != 1 {
		t.Fatal("partial archive left after corruption", entries, err)
	}
}
