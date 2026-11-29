package s3_test

import (
	"context"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestCreateBucketMakesABucketAndTakesOneItOwnsAlreadyAsMade(t *testing.T) {
	srv := s3test.New(map[string]string{"owner": "o", "other": "x", "nobody": "n"})
	defer srv.Close()
	srv.CreateRegion, srv.Creators = "local", map[string]bool{"owner": true, "other": true}
	c := srv.Client("local", "owner")
	if err := c.CreateBucket(context.Background(), "restore"); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(context.Background(), "restore", "a/b", []byte("x"), nil); err != nil {
		t.Fatalf("the creator writes its new bucket: %v", err)
	}
	if err := c.CreateBucket(context.Background(), "restore"); err != nil {
		t.Fatalf("a bucket its creator owns already counts as made: %v", err)
	}
	if o := srv.Object("restore", "a/b"); o == nil {
		t.Fatal("a second create emptied the bucket")
	}
	err := srv.Client("local", "other").CreateBucket(context.Background(), "restore")
	if store.StatusOf(err) != 409 {
		t.Fatalf("another's bucket of the same name is a conflict, got %v", err)
	}
	if err := srv.Client("local", "nobody").CreateBucket(context.Background(), "fresh"); store.StatusOf(err) != 403 {
		t.Fatalf("a key that may create no bucket: %v", err)
	}
}
