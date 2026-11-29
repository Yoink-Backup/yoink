package offline_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var blobs = repository.DataSet{Cluster: "inner", Namespace: "registry", Name: "blobs"}

// pointRun writes a procedure point with the object set "blobs" as a seal does: each object's parts in the objects
// repository, the set's index right after the catalog in the point's archive, vouched for by the manifest.
func pointRun(t *testing.T, f *fixture, region string, objects map[string]string) {
	t.Helper()
	ctx := context.Background()
	recipients, _ := repository.ParseRecipients([]string{f.escrow.Recipient().String()})
	c := f.srv.Client(region, "writer")
	index := repository.BucketIndex{Bucket: "source"}
	var refs []string
	var counts []int
	for key, body := range objects {
		id := repository.NewObjectID()
		sum := sha256.Sum256([]byte(body))
		o := repository.BucketObject{Key: key, SourceVersion: "v1", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:]), ID: id}
		upload := func(ctx context.Context, name string, data []byte) error {
			var n int
			if _, err := fmt.Sscanf(name, "data/%05d.age", &n); err != nil {
				return err
			}
			part := repository.ObjectPartName(id, n)
			partKey, _ := blobs.ObjectPartKey(part)
			o.Parts = append(o.Parts, repository.ObjectPart{Name: part, VersionID: "local", Size: int64(len(data)), SHA256: store.Checksum(data)})
			return c.Put(ctx, "objects-"+region, partKey, data, map[string]string{s3.HeaderChecksum: store.Checksum(data)})
		}
		if _, err := repository.Write(ctx, strings.NewReader(body), recipients, upload, 2048, "object"); err != nil {
			t.Fatal(err)
		}
		index.Objects = append(index.Objects, o)
		refs, counts = append(refs, id), append(counts, len(o.Parts))
	}
	rawIndex, _ := json.Marshal(index)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, e := range []struct {
		name string
		body []byte
	}{{"catalog.json", []byte(`{}`)}, {repository.ObjectSetEntry("blobs"), rawIndex}, {"point/objects.json", []byte(`{"objects":[]}`)}, {"evidence.json", []byte(`[]`)}} {
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.body)), Mode: 0o644})
		_, _ = tw.Write(e.body)
	}
	_ = tw.Close()
	run := "20261126t040000z"
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := blobs.ObjectKey(run, name)
		return c.Put(ctx, "repo-"+region, key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	}
	payload, err := repository.Write(ctx, &archive, recipients, upload, 2048, repository.PointArchive)
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: "procedure", DataSet: blobs, Run: run, Tier: "T0", Recipients: []string{f.escrow.Recipient().String()},
		Payload: payload, References: refs, ReferencePartCounts: counts,
		Checks: map[string]string{repository.ObjectSetCheck("blobs"): repository.Digest(rawIndex), "catalog": repository.Digest([]byte(`{}`))}}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
}

func TestAPointWithAnObjectSetRestoresAsItsArchiveAndItsObjects(t *testing.T) {
	objects := map[string]string{"a": "first", "dir/b": strings.Repeat("large ", 1000)}
	f := setup(t)
	pointRun(t, f, "region-b", objects)
	dir := t.TempDir()
	args := []string{"restore", "registry/blobs", "--bucket", "region-b/repo-region-b", "--object-bucket", "region-b/objects-region-b"}
	if code := offline.Main(context.Background(), withStores(append(args, "--to", dir)), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	base := filepath.Join(dir, "inner-registry-blobs-20261126t040000z")
	if _, err := os.Stat(base + ".tar"); err != nil {
		t.Fatal(err)
	}
	for key, body := range objects {
		got, err := os.ReadFile(filepath.Join(base+".objectsets", "blobs", filepath.FromSlash(key)))
		if err != nil || string(got) != body {
			t.Fatalf("%s: %v", key, err)
		}
	}
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code != 0 {
		t.Fatalf("verify: exit %d: %s", code, f.errOut)
	}
	b := f.srv.Buckets["objects-region-b"]
	for k := range b.Versions {
		delete(b.Versions, k)
		delete(b.Objects, k)
		break
	}
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code == 0 {
		t.Fatal("a point verified although an object of its set is gone")
	}
}
