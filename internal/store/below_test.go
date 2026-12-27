package store_test

import (
	"context"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Below a prefix, keys are taken and returned relative to it, in listings of versions too.
func TestBelowTakesAndAnswersRelativeKeys(t *testing.T) {
	srv := s3test.New(map[string]string{"k": "s"})
	t.Cleanup(srv.Close)
	srv.AddBucket("b", "region-a", 1, map[string][]string{"k": {s3test.Put, s3test.Get, s3test.List, s3test.ListVersions, s3test.GetVersion}})
	ctx := context.Background()
	below := store.Below(srv.Client("region-a", "k").Bucket("b"), "p/q/")
	if _, err := below.Put(ctx, "x/y", []byte("body"), true); err != nil {
		t.Fatal(err)
	}
	if srv.Object("b", "p/q/x/y") == nil {
		t.Fatalf("written to %v", srv.Keys("b"))
	}
	objects, err := below.List(ctx, "x/")
	if err != nil || len(objects) != 1 || objects[0].Key != "x/y" {
		t.Fatalf("%v %v", objects, err)
	}
	versions, err := below.ListVersions(ctx, "x/")
	if err != nil || len(versions) != 1 || versions[0].Key != "x/y" {
		t.Fatalf("%v %v", versions, err)
	}
	if got, err := below.Get(ctx, "x/y", versions[0].VersionID, "", 10); err != nil || string(got) != "body" {
		t.Fatalf("%q %v", got, err)
	}
}
