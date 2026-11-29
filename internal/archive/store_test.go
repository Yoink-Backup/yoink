package archive_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
)

// A kept log lies in its run's place in the bucket: its object in clear without the log, the log encrypted, and both
// read back as they were written; a list leaves the logs out.
func TestAStepLogIsKeptEncryptedInItsRunsPlace(t *testing.T) {
	store, srv := archivetest.Store(t)
	ctx := context.Background()
	secret := `psql: error: FATAL:  password authentication failed for user "backup" (row 42: alice@example.org)`
	if err := store.Put(ctx, archivetest.StepLog("shop", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", secret)); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, archivetest.StepLog("shop", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "again")); !errors.Is(err, archive.ErrExists) {
		t.Fatalf("a kept log is never replaced: %v", err)
	}
	keys := srv.Keys(archivetest.Bucket)
	if strings.Join(keys, " ") != "logs/shop/uid-1/capture-1/yk-uid-1-c1-a1-x.age logs/shop/uid-1/capture-1/yk-uid-1-c1-a1-x.json" {
		t.Fatalf("keys %v", keys)
	}
	for _, key := range keys {
		if bytes.Contains(srv.Object(archivetest.Bucket, key).Body, []byte("alice@example.org")) {
			t.Fatalf("%s holds the log in clear", key)
		}
	}
	if !bytes.HasPrefix(srv.Object(archivetest.Bucket, keys[0]).Body, []byte("age-encryption.org/v1\n")) {
		t.Fatal("the log is an age file")
	}
	got, err := store.Get(ctx, "shop", archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x"))
	if err != nil || got.Log != secret || got.Labels[archive.LabelRun] != "uid-1" || got.UID == "" || got.CreationTimestamp.IsZero() {
		t.Fatalf("get: %+v %v", got, err)
	}
	if err := store.Put(ctx, archivetest.StepLog("web", "uid-2", "target", "yk-uid-2-target-postgres", "server log")); err != nil {
		t.Fatal(err)
	}
	all, err := store.List(ctx, "")
	if err != nil || len(all) != 2 || all[0].Log != "" || all[1].Log != "" {
		t.Fatalf("list of every namespace, without the logs: %+v %v", all, err)
	}
	shop, err := store.List(ctx, "shop")
	if err != nil || len(shop) != 1 || shop[0].Namespace != "shop" {
		t.Fatalf("list of a namespace: %+v %v", shop, err)
	}
	if _, err := store.Get(ctx, "web", archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x")); !errors.Is(err, archive.ErrNotFound) {
		t.Fatalf("another namespace's log is not found: %v", err)
	}
	other, _ := age.GenerateX25519Identity()
	if _, err := (archive.Store{Client: store.Client, Bucket: store.Bucket, Identity: other}).Get(ctx, "shop", shop[0].Name); err == nil {
		t.Fatal("another identity reads the log")
	}
	if err := store.Delete(ctx, "shop", shop[0].Name); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, "shop", shop[0].Name); !errors.Is(err, archive.ErrNotFound) {
		t.Fatalf("a deleted log is gone: %v", err)
	}
	if left := srv.Keys(archivetest.Bucket); len(left) != 2 || !strings.HasPrefix(left[0], "logs/web/") {
		t.Fatalf("both objects of the deleted log go: %v", left)
	}
}

// A StepLog an earlier release kept names the API group and label keys it had then: it is read as the API's own, so
// its run's selector finds it and its run's prune removes it.
func TestAStepLogOfAnEarlierReleaseIsReadUnderTheCurrentNames(t *testing.T) {
	store, srv := archivetest.Store(t)
	ctx := context.Background()
	if err := store.Put(ctx, archivetest.StepLog("shop", "uid-1", "capture-1", "yk-uid-1-c1-a1-x", "log")); err != nil {
		t.Fatal(err)
	}
	key := "logs/shop/uid-1/capture-1/yk-uid-1-c1-a1-x.json"
	earlier := srv.Object(archivetest.Bucket, key).Body
	earlier = bytes.ReplaceAll(earlier, []byte(archive.GroupVersion.String()), []byte("archive.earlier.example/"+archive.Version))
	earlier = bytes.ReplaceAll(earlier, []byte(`"`+api.Domain+`/`), []byte(`"earlier.example/`))
	srv.Object(archivetest.Bucket, key).Body = earlier
	for _, read := range []func() (*archive.StepLog, error){
		func() (*archive.StepLog, error) {
			return store.Get(ctx, "shop", archive.Name("uid-1", "capture-1", "yk-uid-1-c1-a1-x"))
		},
		func() (*archive.StepLog, error) {
			all, err := store.List(ctx, "shop")
			if err != nil || len(all) != 1 {
				return nil, errors.New("one log listed")
			}
			return &all[0], nil
		},
	} {
		got, err := read()
		if err != nil || got.APIVersion != archive.GroupVersion.String() || got.Labels[archive.LabelRun] != "uid-1" ||
			got.Labels[archive.LabelStep] != "capture-1" || got.Labels[archive.LabelAttempt] == "" || len(got.Labels) != 3 {
			t.Fatalf("an earlier log read as %+v, %v", got, err)
		}
	}
}
