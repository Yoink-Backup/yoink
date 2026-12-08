package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle/bundletest"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func runtimeJSON(t *testing.T, kind, namespace, name, digest, registry string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": namespace, "uid": "uid-" + name, "generation": 1},
		"spec": map[string]any{"image": map[string]any{"digest": digest, "platform": "linux/amd64",
			"sources": []any{map[string]any{"registry": registry}, map[string]any{"recoveryBundle": true}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// copyLayout copies an OCI layout's files, as crane pull writes them.
func copyLayout(t *testing.T, from, to string) error {
	t.Helper()
	return filepath.WalkDir(from, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0700)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), data, 0600)
	})
}

func TestBundleValidatesRuntimeInputBeforePublishing(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for name, input := range map[string]string{
		"null list":               "null",
		"missing image":           `[{"metadata":{"name":"worker"},"spec":{}}]`,
		"bad digest":              `[{"spec":{"image":{"digest":"sha256:abc","platform":"linux/amd64"}}}]`,
		"bad platform":            `[{"spec":{"image":{"digest":"` + digest + `","platform":"linux"}}}]`,
		"bad registry":            `[{"spec":{"image":{"digest":"` + digest + `","platform":"linux/amd64","sources":[{"registry":"repository:latest"}]}}}]`,
		"missing retained source": `[{"spec":{"image":{"digest":"` + digest + `","platform":"linux/amd64","sources":[{"registry":"registry.example/library/tool"}]}}}]`,
		"empty array":             "[]",
	} {
		t.Run(name, func(t *testing.T) {
			srv := s3test.New(map[string]string{"bundler": "b"})
			t.Cleanup(srv.Close)
			srv.AddBucket("bundles-a", "region-a", 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}})
			dir := t.TempDir()
			file := filepath.Join(dir, "runtimes.json")
			if err := os.WriteFile(file, []byte(input), 0600); err != nil {
				t.Fatal(err)
			}
			deps := bundleDeps{
				now:    time.Now,
				getenv: func(k string) string { return map[string]string{s3.EnvAccessKey: "bundler", s3.EnvSecretKey: "b"}[k] },
				open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
					return srv.Client(spec.Region, creds.AccessKey).Bucket(spec.Bucket), nil
				},
				executable: func() (string, error) { return bundletest.Binary(t, "the program"), nil },
				pull:       func(context.Context, string, string, string, string) error { return errors.New("image unavailable") },
			}
			args := []string{"--cluster", "staging", "--bucket", "region-a/bundles-a", "--region-endpoint", "region-a=" + srv.URL, "--stage-in", dir, "--runtimes", file}
			var out, diagnostics bytes.Buffer
			err := runBundle(t.Context(), args, &out, &diagnostics, deps)
			// An empty cluster runtime list can be serialized as null by the coordinator.
			if input == "[]" || input == "null" {
				if err != nil || len(srv.Keys("bundles-a")) != 4 {
					t.Fatalf("empty runtime list: run = %v, stored objects = %d, want a binary-only bundle", err, len(srv.Keys("bundles-a")))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "runtime") || len(srv.Keys("bundles-a")) != 0 {
				t.Fatalf("run = %v, stored objects = %d, want an input error before publication", err, len(srv.Keys("bundles-a")))
			}
		})
	}
}

func TestTheBundleHoldsEveryDeclaredImageOnceAndPullsOnlyWhatTheStoresLack(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"bundler": "b"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	for region, bucket := range map[string]string{"region-a": "bundles-a", "region-b": "bundles-b"} {
		srv.AddBucket(bucket, region, 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}})
	}
	postgres, postgresDigest := bundletest.ImageWithoutMediaType(t, "a database")
	python, pythonDigest := bundletest.Image(t, "an interpreter")
	images := map[string]string{"registry.example/library/postgres": postgres, "registry.example/library/python": python}
	raws := [][]byte{
		runtimeJSON(t, "ClusterBackupRuntime", "", "postgres-17", postgresDigest, "registry.example/library/postgres"),
		// the same image under another name: one entry
		runtimeJSON(t, "ClusterBackupRuntime", "", "postgres-17-server", postgresDigest, "registry.example/library/postgres"),
		runtimeJSON(t, "BackupRuntime", "shop", "tools", pythonDigest, "registry.example/library/python"),
	}
	pulls := 0
	deps := bundleDeps{
		runtimes: func(context.Context) ([][]byte, error) { return raws, nil },
		pull: func(_ context.Context, registry, _, _, dest string) error {
			pulls++
			layout, ok := images[registry]
			if !ok {
				return errors.New("no such repository")
			}
			return copyLayout(t, layout, dest)
		},
		executable: func() (string, error) { return bundletest.Binary(t, "the program"), nil },
		open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			return srv.Client(spec.Region, creds.AccessKey).Bucket(spec.Bucket), nil
		},
		getenv: func(k string) string { return map[string]string{s3.EnvAccessKey: "bundler", s3.EnvSecretKey: "b"}[k] },
		now:    func() time.Time { return now },
	}
	args := []string{"--cluster", "staging", "--bucket", "region-a/bundles-a", "--bucket", "region-b/bundles-b",
		"--region-endpoint", "region-a=" + srv.URL, "--region-endpoint", "region-b=" + srv.URL, "--s3-path-style", "--stage-in", t.TempDir()}
	var out, diagnostics bytes.Buffer
	if err := runBundle(t.Context(), args, &out, &diagnostics, deps); err != nil {
		t.Fatalf("%v\n%s", err, &diagnostics)
	}
	if pulls != 2 || !strings.HasPrefix(out.String(), "bundles/staging/20261130T120000Z/bundle.json sha256:") {
		t.Fatalf("pulls %d, out %s", pulls, &out)
	}
	recorded := strings.Fields(out.String())[1]
	reader := bundlestore.Bucket{Store: srv.Client("region-b", "bundler").Bucket("bundles-b"), Name: "region-b/bundles-b"}
	b, _, err := bundlestore.Fetch(t.Context(), reader, "bundles/staging/20261130T120000Z/", t.TempDir(), recorded)
	if err != nil || len(b.Images) != 2 || b.Binary.Size != int64(len("the program")) {
		t.Fatalf("Fetch = %+v, %v", b, err)
	}

	// an hour later nothing changed: no pull, no new bundle
	now = now.Add(time.Hour)
	pulls = 0
	out.Reset()
	if err := runBundle(t.Context(), args, &out, &diagnostics, deps); err != nil || pulls != 0 {
		t.Fatalf("second run: %v, %d pulls", err, pulls)
	}
	if got := out.String(); got != "bundles/staging/20261130T120000Z/bundle.json "+recorded+"\n" {
		t.Fatalf("second run printed %q, want the unchanged bundle", got)
	}

	// a runtime no source supplies is reported, and the rest is published all the same
	now = now.Add(time.Hour)
	_, brokenDigest := bundletest.Image(t, "gone from every registry")
	raws = append(raws, runtimeJSON(t, "BackupRuntime", "shop", "gone", brokenDigest, "registry.example/library/gone"))
	out.Reset()
	diagnostics.Reset()
	err = runBundle(t.Context(), args, &out, &diagnostics, deps)
	if err == nil || !strings.Contains(err.Error(), "lacks 1 of 3 images") || !strings.Contains(err.Error(), brokenDigest) {
		t.Fatalf("run with an unpullable image = %v", err)
	}
	fields := strings.Fields(out.String())
	partial, _, err := bundlestore.Fetch(t.Context(), reader, strings.TrimSuffix(fields[0], "bundle.json"), t.TempDir(), fields[1])
	if err != nil || len(partial.Images) != 2 {
		t.Fatalf("partial bundle = %+v, %v", partial, err)
	}
}

func TestAnImageArgumentIsKeptFromItsFirstSourceThatSuppliesIt(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"bundler": "b"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	srv.AddBucket("bundles-a", "region-a", 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}})
	platform, digest := bundletest.Image(t, "the platform's image")
	var tried []string
	deps := bundleDeps{
		runtimes: func(context.Context) ([][]byte, error) { return nil, nil },
		pull: func(_ context.Context, registry, _, _, dest string) error {
			tried = append(tried, registry)
			if registry != "mirror.example/platform/yoink" {
				return errors.New("the registry is gone")
			}
			return copyLayout(t, platform, dest)
		},
		executable: func() (string, error) { return bundletest.Binary(t, "the program"), nil },
		open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			return srv.Client(spec.Region, creds.AccessKey).Bucket(spec.Bucket), nil
		},
		getenv: func(k string) string { return map[string]string{s3.EnvAccessKey: "bundler", s3.EnvSecretKey: "b"}[k] },
		now:    func() time.Time { return now },
	}
	args := []string{"--cluster", "staging", "--bucket", "region-a/bundles-a", "--region-endpoint", "region-a=" + srv.URL, "--s3-path-style",
		"--image", "registry.example/platform/yoink:main-abc@" + digest, "--image", "mirror.example/platform/yoink:main-abc@" + digest,
		"--image-platform", "linux/amd64", "--stage-in", t.TempDir()}
	var out, diagnostics bytes.Buffer
	if err := runBundle(t.Context(), args, &out, &diagnostics, deps); err != nil {
		t.Fatalf("%v\n%s", err, &diagnostics)
	}
	if len(tried) != 2 || tried[0] != "registry.example/platform/yoink" {
		t.Fatalf("tried %v: want the first source, then the second", tried)
	}
	reader := bundlestore.Bucket{Store: srv.Client("region-a", "bundler").Bucket("bundles-a"), Name: "region-a/bundles-a"}
	b, _, err := bundlestore.Fetch(t.Context(), reader, "bundles/staging/20261130T120000Z/", t.TempDir(), strings.Fields(out.String())[1])
	if err != nil || len(b.Images) != 1 || b.Images[0].Digest != digest || b.Images[0].Ref != "registry.example/platform/yoink" {
		t.Fatalf("bundle %+v, %v", b, err)
	}
}

func TestMissingRequiredChecksEachUnbundledPinOnceInArgumentOrder(t *testing.T) {
	srv := s3test.New(map[string]string{"bundler": "b"})
	t.Cleanup(srv.Close)
	srv.AddBucket("bundles-a", "region-a", 730, map[string][]string{"bundler": {s3test.Get}})
	stores := []bundlestore.Store{bundlestore.Bucket{Store: srv.Client("region-a", "bundler").Bucket("bundles-a"), Name: "region-a/bundles-a"}}
	held := runtimebundle.BundleImage{Digest: "sha256:" + strings.Repeat("a", 64), Platform: "linux/amd64"}
	otherPlatform := requiredImage{held.Digest, "linux/arm64"}
	otherDigest := requiredImage{"sha256:" + strings.Repeat("b", 64), held.Platform}
	required := []requiredImage{otherDigest, {held.Digest, held.Platform}, otherPlatform, otherDigest, otherPlatform}
	got, err := missingRequired(t.Context(), stores, []runtimebundle.BundleImage{held}, required)
	want := []string{otherDigest.digest + "=" + otherDigest.platform, otherPlatform.digest + "=" + otherPlatform.platform}
	if err != nil || !slices.Equal(got, want) || srv.Count(http.MethodHead) != 2 {
		t.Fatalf("missing = %v, err=%v, HEAD requests=%d; want %v and two requests", got, err, srv.Count(http.MethodHead), want)
	}
}

// The images earlier points froze must stay in the stores: a run checks each one it is told points need, and its
// summary names those no store holds, so the platform reports a point the bundle cannot replay.
func TestTheSummaryNamesTheImagesPointsNeedThatTheStoresLack(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"bundler": "b"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	srv.AddBucket("bundles-a", "region-a", 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}})
	tool, toolDigest := bundletest.Image(t, "a tool")
	_, goneDigest := bundletest.Image(t, "an image an earlier point froze, never bundled")
	deps := bundleDeps{
		runtimes: func(context.Context) ([][]byte, error) {
			return [][]byte{runtimeJSON(t, "BackupRuntime", "shop", "tools", toolDigest, "registry.example/library/tool")}, nil
		},
		pull:       func(_ context.Context, _, _, _, dest string) error { return copyLayout(t, tool, dest) },
		executable: func() (string, error) { return bundletest.Binary(t, "the program"), nil },
		open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			return srv.Client(spec.Region, creds.AccessKey).Bucket(spec.Bucket), nil
		},
		getenv: func(k string) string { return map[string]string{s3.EnvAccessKey: "bundler", s3.EnvSecretKey: "b"}[k] },
		now:    func() time.Time { return now },
	}
	summary := filepath.Join(t.TempDir(), "summary.json")
	args := []string{"--cluster", "staging", "--bucket", "region-a/bundles-a", "--region-endpoint", "region-a=" + srv.URL, "--s3-path-style",
		"--stage-in", t.TempDir(), "--summary", summary,
		"--require", toolDigest + "=linux/amd64", "--require", goneDigest + "=linux/amd64"}
	for _, bad := range [][]string{
		{"--require", "no-platform"},
		{"--require", "sha256:abc=linux/amd64"},
		{"--require", toolDigest + "=wrong"},
		{"--source-timeout", "0s"},
		{"--relock-within", "-1h"},
		{"--image", "registry.example/library/tool@sha256:abc"},
		{"--image", "@" + toolDigest},
		{"--image-platform", "wrong", "--image", "registry.example/library/tool@" + toolDigest},
	} {
		t.Run(strings.Join(bad, " "), func(t *testing.T) {
			var out, diagnostics bytes.Buffer
			err := runBundle(t.Context(), append(args, bad...), &out, &diagnostics, deps)
			if keys := srv.Keys("bundles-a"); len(keys) != 0 {
				t.Fatalf("invalid option published %d objects", len(keys))
			}
			if err == nil || !strings.Contains(err.Error(), strings.TrimLeft(bad[0], "-")) {
				t.Fatalf("want an error naming %s, got %v", bad[0], err)
			}
		})
	}
	var out, diagnostics bytes.Buffer
	// An existing image for another architecture is missing for the requested platform.
	args = append(args, "--require", toolDigest+"=linux/arm64")
	err := runBundle(t.Context(), args, &out, &diagnostics, deps)
	if err == nil || !strings.Contains(err.Error(), "2 image") {
		t.Fatalf("run = %v: want the missing required image reported", err)
	}
	raw, err := os.ReadFile(summary)
	if err != nil {
		t.Fatal(err)
	}
	var s bundlestore.Summary
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.Images != 1 || len(s.Missing) != 0 || len(s.RequiredMissing) != 2 || s.RequiredMissing[0] != goneDigest+"=linux/amd64" || s.RequiredMissing[1] != toolDigest+"=linux/arm64" ||
		!strings.HasPrefix(s.Prefix, "bundles/staging/") || !strings.HasPrefix(s.Digest, "sha256:") {
		t.Fatalf("summary %s", raw)
	}
	t.Run("a large missing-image report fits the termination message", func(t *testing.T) {
		const count = 30
		deps.pull = func(context.Context, string, string, string, string) error { return errors.New("image unavailable") }
		for i := range count {
			digest := fmt.Sprintf("sha256:%064x", i)
			args = append(args, "--image", "registry.example/library/tool@"+digest, "--require", digest+"=linux/amd64")
		}
		if err := runBundle(t.Context(), args, &out, &diagnostics, deps); err == nil {
			t.Fatal("run succeeded with missing images")
		}
		raw, err := os.ReadFile(summary)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > reportLimit {
			t.Fatalf("summary needs %d bytes, Kubernetes keeps %d", len(raw), reportLimit)
		}
		var report bundlestore.Summary
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		if report.MissingCount != count || report.RequiredMissingCount != count+2 ||
			len(report.Missing) == 0 || len(report.RequiredMissing) != bundlestore.MaxListed || report.Digest == "" {
			t.Fatalf("unexpected summary: %s", raw)
		}
	})
}

// A bundle store may lie on any backend the platform's drivers reach: --driver names a region's, and a Google Cloud
// Storage store, whose driver locks each write itself, takes the days with --lock-days. The run publishes into it
// through the driver, which locks every object, and the bundle fetches back from it.
func TestTheBundleGoesIntoAStoreOfAnyDriver(t *testing.T) {
	srv := gcstest.New(map[string]string{"GOOG1BUNDLER": "bundler-secret"}, "bundles-c")
	t.Cleanup(srv.Close)
	var opened []backend.Spec
	deps := bundleDeps{
		runtimes:   func(context.Context) ([][]byte, error) { return nil, nil },
		pull:       func(context.Context, string, string, string, string) error { return errors.New("no image") },
		executable: func() (string, error) { return bundletest.Binary(t, "the program"), nil },
		open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			opened = append(opened, spec)
			return backend.Open(spec, creds)
		},
		getenv: func(k string) string {
			return map[string]string{s3.EnvAccessKey: "GOOG1BUNDLER", s3.EnvSecretKey: "bundler-secret"}[k]
		},
		now: time.Now,
	}
	base := []string{"--cluster", "staging", "--bucket", "region-c/bundles-c", "--region-endpoint", "region-c=" + srv.URL, "--driver", "region-c=gcs", "--stage-in", t.TempDir()}
	for _, bad := range [][]string{nil, {"--lock-days", "region-c=0"}, {"--lock-days", "region-c=30", "--lock-days", "region-a=30"}} {
		if err := runBundle(t.Context(), append(append([]string(nil), base...), bad...), io.Discard, io.Discard, deps); err == nil {
			t.Errorf("%v: a Google Cloud Storage store without its days, or days of another store, was accepted", bad)
		}
	}
	var out, diagnostics bytes.Buffer
	if err := runBundle(t.Context(), append(base, "--lock-days", "region-c=30"), &out, &diagnostics, deps); err != nil {
		t.Fatalf("%v\n%s", err, &diagnostics)
	}
	if len(opened) == 0 || opened[0].Driver != "gcs" || opened[0].Days != 30 || opened[0].Bucket != "bundles-c" {
		t.Fatalf("opened %+v", opened)
	}
	reader, err := backend.Open(opened[0], store.Credentials{AccessKey: "GOOG1BUNDLER", SecretKey: "bundler-secret"})
	if err != nil {
		t.Fatal(err)
	}
	src := bundlestore.Bucket{Store: reader, Name: "region-c/bundles-c"}
	prefix, err := bundlestore.Newest(t.Context(), src, "staging")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bundlestore.Fetch(t.Context(), src, prefix, t.TempDir(), strings.Fields(out.String())[1]); err != nil {
		t.Fatal(err)
	}
	if o := srv.Live("bundles-c", prefix+"bundle.json"); o == nil || o.LockMode != store.Compliance || o.LockUntil.Before(time.Now().AddDate(0, 0, 29)) {
		t.Fatalf("the bundle is locked %+v", o)
	}
}
