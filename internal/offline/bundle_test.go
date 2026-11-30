package offline_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle/bundletest"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A person without the cluster, its registry or its forge fetches the newest bundle with the restore key, checks it
// against the recorded SHA-256 and gets the program and every runtime image; the second region serves when the first
// is gone.
func TestARecoveryBundleIsFetchedAndVerifiedOffline(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"bundler": "b", "restore": "one-day"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	srv.AddBucket("bundles-b", "region-b", 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List}})
	srv.AddBucket("bundles-a", "region-a", 730, map[string][]string{"bundler": {s3test.Put, s3test.Get, s3test.List}})

	dir := t.TempDir()
	layout, digest := bundletest.Image(t, "a database")
	image, err := runtimebundle.AddImage(t.Context(), dir, layout, digest, "linux/amd64", "registry.example/library/postgres")
	if err != nil {
		t.Fatal(err)
	}
	binary, err := runtimebundle.AddBinary(dir, bundletest.Binary(t, "the program"), "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	b := runtimebundle.Bundle{Version: 1, Cluster: "staging", Created: now, Binary: binary, Images: []runtimebundle.BundleImage{image}}
	recorded, err := runtimebundle.Write(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	dest := bundlestore.S3{Client: srv.Client("region-b", "bundler"), Region: "region-b", Bucket: "bundles-b"}
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, []bundlestore.Store{dest}, now, time.Hour, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	var out, errs bytes.Buffer
	env := &offline.Env{Out: &out, Err: &errs, Now: func() time.Time { return now },
		Client: func(region string, _ func(string) string, creds store.Credentials) *s3.Client {
			c := srv.Client(region, creds.AccessKey)
			c.Creds = creds
			return c
		},
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": "one-day"}[k]
		},
	}
	to := t.TempDir()
	// region-a's bucket refuses the restore key: the fetch goes on to region-b
	args := withStores([]string{"fetch-bundle", "--cluster", "staging", "--digest", recorded, "--to", to,
		"--bucket", "region-a/bundles-a", "--bucket", "region-b/bundles-b"})
	if code := offline.Main(t.Context(), args, env); code != 0 {
		t.Fatalf("fetch-bundle = %d\n%s%s", code, &out, &errs)
	}
	if !strings.Contains(out.String(), "verified bundle "+recorded) || !strings.Contains(errs.String(), "region-b") {
		t.Fatalf("out %s errs %s", &out, &errs)
	}
	got, err := os.ReadFile(filepath.Join(to, "blobs", "sha256", strings.TrimPrefix(binary.Digest, "sha256:")))
	if err != nil || string(got) != "the program" {
		t.Fatalf("binary %q, %v", got, err)
	}
	// the fetched layout is one any runtime command reads
	out.Reset()
	if code := offline.Main(t.Context(), []string{"verify-runtime", "--layout", to, "--digest", digest, "--platform", "linux/amd64"}, env); code != 0 {
		t.Fatalf("verify-runtime of the fetched bundle = %d %s", code, &errs)
	}
	out.Reset()
	if code := offline.Main(t.Context(), []string{"verify-bundle", "--bundle", to, "--digest", recorded}, env); code != 0 || !strings.Contains(out.String(), "1 images") {
		t.Fatalf("verify-bundle = %d %s %s", code, &out, &errs)
	}
	// another record is refused
	if code := offline.Main(t.Context(), []string{"verify-bundle", "--bundle", to, "--digest", "sha256:" + strings.Repeat("0", 64)}, env); code != 1 {
		t.Fatalf("verify-bundle with another record = %d", code)
	}
}
