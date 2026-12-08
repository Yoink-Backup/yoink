package offline_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle/bundletest"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// No driver is second class offline: a repository and a bundle store on Google Cloud Storage, named with --driver,
// are listed, restored, verified and fetched from through the gcs driver as an S3 one is through the s3 driver, with
// nothing but the HMAC key and the escrowed key.
func TestOfflineCommandsReadARepositoryOfAnotherDriver(t *testing.T) {
	ctx := context.Background()
	srv := gcstest.New(map[string]string{"GOOG1WRITER": "writer-secret", "GOOG1RESTORE": "restore-secret"}, "repo-c", "bundles-c")
	t.Cleanup(srv.Close)
	open := func(bucket, key, secret string, days int) store.Store {
		t.Helper()
		st, err := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: bucket, Days: days, Key: store.Credentials{AccessKey: key, SecretKey: secret}})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	escrow, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{escrow.Recipient().String()})
	plain := bytes.Repeat([]byte("PGDMP custom format "), 300)
	repo := open("repo-c", "GOOG1WRITER", "writer-secret", 30)
	for _, run := range []string{"20261123t040000z", "20261124t040000z"} {
		upload := func(ctx context.Context, name string, body []byte) error {
			key, _ := ds.ObjectKey(run, name)
			_, err := repo.Put(ctx, key, body, true)
			return err
		}
		payload, err := repository.Write(ctx, bytes.NewReader(plain), recipients, upload, 2048, repository.PointArchive)
		if err != nil {
			t.Fatal(err)
		}
		m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "T2", Recipients: []string{escrow.Recipient().String()}, Payload: payload}
		if err := repository.Commit(ctx, m, upload); err != nil {
			t.Fatal(err)
		}
	}
	var out, errs bytes.Buffer
	env := &offline.Env{In: strings.NewReader(""), Out: &out, Err: &errs, Version: "test", Now: time.Now,
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "GOOG1RESTORE", "AWS_SECRET_ACCESS_KEY": "restore-secret"}[k]
		},
		Secret: func(string) (string, error) { return escrow.String(), nil },
	}
	stores := []string{"--bucket", "region-c/repo-c", "--region-endpoint", "region-c=" + srv.URL, "--driver", "region-c=gcs"}
	run := func(args ...string) {
		t.Helper()
		out.Reset()
		errs.Reset()
		if code := offline.Main(ctx, append(args, stores...), env); code != 0 {
			t.Fatalf("%v: exit %d: %s%s", args, code, &out, &errs)
		}
	}
	run("status")
	if !strings.Contains(out.String(), "web-app/web-app-postgresql") || !strings.Contains(out.String(), "2026-11-24T04:00:00Z") {
		t.Fatalf("status: %s", &out)
	}
	run("restore", "web-app/web-app-postgresql", "--verify-only")
	if !strings.Contains(out.String(), "verified") {
		t.Fatalf("verify-only: %s", &out)
	}
	to := t.TempDir()
	run("restore", "web-app/web-app-postgresql", "--to", to, "--at", "2026-11-23T12:00:00Z")
	if got, err := os.ReadFile(filepath.Join(to, "steel-web-app-web-app-postgresql-20261123t040000z.tar")); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("restored %d bytes: %v", len(got), err)
	}

	// the recovery bundle, published into a Google Cloud Storage bundle store and fetched back from it
	dir := t.TempDir()
	binary, err := runtimebundle.AddBinary(dir, bundletest.Binary(t, "the program"), "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	b := runtimebundle.Bundle{Version: 1, Cluster: "staging", Created: time.Now().UTC(), Binary: binary}
	recorded, err := runtimebundle.Write(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	dest := bundlestore.Bucket{Store: open("bundles-c", "GOOG1WRITER", "writer-secret", 30), Name: "region-c/bundles-c"}
	if _, _, err := bundlestore.Publish(ctx, dir, b, nil, []bundlestore.Store{dest}, time.Now(), time.Hour, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	stores[1] = "region-c/bundles-c"
	fetched := t.TempDir()
	run("fetch-bundle", "--cluster", "staging", "--digest", recorded, "--to", fetched)
	if !strings.Contains(out.String(), "verified bundle "+recorded) {
		t.Fatalf("fetch-bundle: %s%s", &out, &errs)
	}
}
