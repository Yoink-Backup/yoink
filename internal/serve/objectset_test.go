package serve

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/worker"
)

func TestASealReadsEachObjectSetsCredentialFromItsDirectory(t *testing.T) {
	dir, creds := t.TempDir(), t.TempDir()
	if sets, err := sealObjectSets(dir); err != nil || sets != nil {
		t.Fatalf("a seal without object sets reads none: %v %v", sets, err)
	}
	for name, v := range map[string]string{"endpoint": "s3.example\n", "region": "region-1", "bucket": "src", "access-key-id": "reader", "secret-access-key": "secret\n"} {
		if err := os.WriteFile(filepath.Join(creds, name), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw := `[{"artifact":"blobs","inventory":"objects.json","credentials":"` + creds + `"}]`
	if err := os.WriteFile(filepath.Join(dir, "objectsets.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	sets, err := sealObjectSets(dir)
	want := worker.ObjectSet{Artifact: "blobs", Inventory: "objects.json", Source: worker.BucketSource{
		Endpoint: "https://s3.example", Region: "region-1", Bucket: "src", AccessKey: "reader", SecretKey: "secret"}}
	if err != nil || len(sets) != 1 || sets[0] != want {
		t.Fatalf("got %+v %v", sets, err)
	}
	if err := os.Remove(filepath.Join(creds, "bucket")); err != nil {
		t.Fatal(err)
	}
	if _, err := sealObjectSets(dir); err == nil {
		t.Fatal("a credential without its bucket must fail the seal")
	}
}
