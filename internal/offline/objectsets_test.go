package offline_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/switchover"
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

// chunkedRun writes a chunked procedure point as a seal does: each chunk of the file compressed and sealed as one part
// in the objects repository, the chunk index in the point's archive, vouched for by the manifest.
func chunkedRun(t *testing.T, f *fixture, region, name string, body []byte) {
	t.Helper()
	ctx := context.Background()
	recipients, _ := repository.ParseRecipients([]string{f.escrow.Recipient().String()})
	c := f.srv.Client(region, "writer")
	x := repository.ChunkIndex{Chunker: repository.ChunkerName}
	file := repository.ChunkedFile{Path: name, Size: int64(len(body)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(body))}
	var refs []string
	var counts []int
	chunker := repository.NewChunker(bytes.NewReader(body), []byte("key"))
	for {
		data, err := chunker.Next()
		if err != nil {
			break
		}
		stored, alg, err := repository.Compress(data, repository.DefaultCompression)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := repository.Seal(stored, recipients)
		if err != nil {
			t.Fatal(err)
		}
		id := repository.NewObjectID()
		part := repository.ObjectPartName(id, 0)
		key, _ := blobs.ObjectPartKey(part)
		if err := c.Put(ctx, "objects-"+region, key, sealed, map[string]string{s3.HeaderChecksum: store.Checksum(sealed)}); err != nil {
			t.Fatal(err)
		}
		sum, storedSum := sha256.Sum256(data), sha256.Sum256(stored)
		file.Chunks = append(file.Chunks, len(x.Chunks))
		x.Chunks = append(x.Chunks, repository.Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Compression: alg,
			StoredSize: int64(len(stored)), StoredSHA256: hex.EncodeToString(storedSum[:]), ID: id,
			Parts: []repository.ObjectPart{{Name: part, VersionID: "local", Size: int64(len(sealed)), SHA256: store.Checksum(sealed)}}})
		refs, counts = append(refs, id), append(counts, 1)
	}
	x.Files = []repository.ChunkedFile{file}
	rawIndex, _ := json.Marshal(x)
	evidence := fmt.Sprintf(`[{"path":"/point/%s","bytes":%d,"digest":%q}]`, name, len(body), file.Digest)
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, e := range []struct {
		name string
		body []byte
	}{{"catalog.json", []byte(`{}`)}, {repository.ChunkIndexEntry, rawIndex}, {"evidence.json", []byte(evidence)}} {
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
		Checks: map[string]string{repository.ChunksCheck: repository.Digest(rawIndex), "catalog": repository.Digest([]byte(`{}`))}}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
}

func TestAChunkedPointRestoresOfflineAsAnArchiveOfItsFiles(t *testing.T) {
	body := bytes.Repeat([]byte("a snapshot's state, "), 200_000) // about 4 MiB, several chunks
	f := setup(t)
	chunkedRun(t, f, "region-b", "raft.snap", body)
	args := []string{"restore", "registry/blobs", "--bucket", "region-b/repo-region-b"}
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code == 0 {
		t.Fatal("a chunked point verified without its objects repository")
	}
	if !strings.Contains(f.errOut.String(), "--object-bucket") {
		t.Fatalf("the refusal does not name --object-bucket: %s", f.errOut)
	}
	args = append(args, "--object-bucket", "region-b/objects-region-b")
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code != 0 {
		t.Fatalf("verify: exit %d: %s", code, f.errOut)
	}
	dir := t.TempDir()
	if code := offline.Main(context.Background(), withStores(append(args, "--to", dir)), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "inner-registry-blobs-20261126t040000z.tar"))
	if err != nil {
		t.Fatal(err)
	}
	r := tar.NewReader(bytes.NewReader(raw))
	found := false
	for {
		h, err := r.Next()
		if err != nil {
			break
		}
		if h.Name == "point/raft.snap" {
			got, _ := io.ReadAll(r)
			found = bytes.Equal(got, body)
		}
	}
	if !found {
		t.Fatal("the archive does not hold the reassembled file")
	}
}

// A refused read names the operation and the bucket that refused it, not only the copy being restored: a restore key
// without the objects repository's version listing failed in "run ... from <repository>: 403 AccessDenied", which sent
// the operator to the wrong bucket.
func TestARefusedReadNamesItsOperationAndBucket(t *testing.T) {
	body := bytes.Repeat([]byte("a snapshot's state, "), 200_000)
	f := setup(t)
	chunkedRun(t, f, "region-b", "raft.snap", body)
	f.srv.Buckets["objects-region-b"].Policy["restore"] = []string{s3test.Get, s3test.List, s3test.GetVersion}
	args := []string{"restore", "registry/blobs", "--bucket", "region-b/repo-region-b", "--object-bucket", "region-b/objects-region-b", "--verify-only"}
	if code := offline.Main(context.Background(), withStores(args), f.env); code == 0 {
		t.Fatal("verified without the objects repository's version listing")
	}
	for _, want := range []string{"ListObjectVersions", "objects-region-b", "403 AccessDenied"} {
		if !strings.Contains(f.errOut.String(), want) {
			t.Errorf("the error does not name %q: %s", want, f.errOut)
		}
	}
}

func TestSwitchoverResumesAnInterruptedObjectSetDownload(t *testing.T) {
	f := setup(t)
	pointRun(t, f, "region-b", map[string]string{"a": "original"})
	b, err := switchover.Load([]string{"../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	b.Plan.Spec.Source.Cluster = blobs.Cluster
	e, err := switchover.Open(switchover.Options{Bundle: b, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	stores := withStores([]string{"--bucket", "region-b/repo-region-b", "--object-bucket", "region-b/objects-region-b"})
	r := offline.SwitchoverSteps{Env: f.env}
	dir := filepath.Join(t.TempDir(), "[points]")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if code := offline.Main(t.Context(), append([]string{"restore", blobs.String(), "--to", dir}, stores...), f.env); code != 0 {
		t.Fatal(f.errOut.String())
	}
	fetch := func() string {
		t.Helper()
		point, err := offline.FetchSwitchoverPoint(&r, t.Context(), e, blobs.String(), "", dir)
		if err != nil {
			t.Fatal(err)
		}
		return point
	}
	legacy := fetch() // a completed older restore works without the store
	if filepath.Dir(legacy) != dir {
		t.Fatal(legacy)
	}
	obj := func(point string) string {
		return filepath.Join(strings.TrimSuffix(point, ".tar")+".objectsets", "blobs", "a")
	}
	if err := os.Truncate(obj(legacy), 2); err != nil {
		t.Fatal(err)
	}
	r.Stores = stores
	recovered := fetch()
	if got, err := os.ReadFile(obj(recovered)); err != nil || string(got) != "original" {
		t.Fatalf("recovered object %q: %v", got, err)
	}
	r.Stores = nil
	if next := fetch(); next != recovered {
		t.Fatalf("resume chose %s after restoring %s", next, recovered)
	}
}
