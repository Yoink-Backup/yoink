package worker

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"github.com/Yoink-Backup/yoink/internal/store"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

func TestRestoreOfflineObjectsToBucket(t *testing.T) {
	server := s3test.New(map[string]string{"reader": "secret"})
	defer server.Close()
	server.CreateRegion, server.Creators = "test", map[string]bool{"reader": true}
	bucket := BucketSource{Endpoint: server.URL, Region: "test", Bucket: "recovered", AccessKey: "reader", SecretKey: "secret"}
	dir := t.TempDir()
	objects := []repository.BucketObject{}
	for i, key := range []string{"a", "a/b"} {
		data := []byte(key)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%08d", i+1)), data, 0o600); err != nil {
			t.Fatal(err)
		}
		objects = append(objects, repository.BucketObject{Key: key, Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256(data)), Metadata: map[string]string{"x-amz-meta-kind": "fixture"}})
	}
	if err := RestoreLocalObjects(t.Context(), bucket, dir, objects, []bool{true, true}); err != nil {
		t.Fatal(err)
	}
	for _, obj := range objects {
		if err := readBack(t.Context(), bucket.client(), bucket.Bucket, obj); err != nil {
			t.Fatal(err)
		}
	}
	// Replaying to an occupied bucket must never replace a written key.
	err := RestoreLocalObjects(t.Context(), bucket, dir, objects, []bool{true, true})
	var storageErr *store.Error
	if !errors.As(err, &storageErr) || storageErr.Status != http.StatusPreconditionFailed {
		t.Fatalf("expected conditional write failure, got %v", err)
	}
	// A corrupt unselected file fails the replay as well.
	if err := os.WriteFile(filepath.Join(dir, "00000002"), []byte("xxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreLocalObjects(t.Context(), bucket, dir, objects, []bool{false, false}); err == nil {
		t.Fatal("accepted corrupt unselected file")
	}
}
