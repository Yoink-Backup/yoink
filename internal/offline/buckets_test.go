package offline_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var lfs = repository.DataSet{Cluster: "inner", Namespace: "gitlab", Name: "lfs"}

// bucketRun writes a bucket data set's run into a region's repositories as a run's platform does: each object's parts
// under objects/<id>/ of the objects repository, its index as the payload of the backups' repository. The index's part versions are region-a's, which another region's copy
// does not have: offline, a part is found by its key.
func bucketRun(t *testing.T, f *fixture, region string, objects map[string]string) {
	t.Helper()
	bucketRunOf(t, f, region, "bucket", objects)
}

// bucketRunOf writes such a run whose manifest names the data set kind given.
func bucketRunOf(t *testing.T, f *fixture, region, kind string, objects map[string]string) {
	t.Helper()
	ctx := context.Background()
	recipients, _ := repository.ParseRecipients([]string{f.escrow.Recipient().String()})
	c := f.srv.Client(region, "writer")
	index := repository.BucketIndex{Bucket: "app-media"}
	keys := make([]string, 0, len(objects))
	for k := range objects {
		keys = append(keys, k)
	}
	for _, key := range keys {
		id := repository.NewObjectID()
		o := repository.BucketObject{Key: key, SourceVersion: "1", Size: int64(len(objects[key])), ID: id}
		sum := sha256.Sum256([]byte(objects[key]))
		o.SHA256 = hex.EncodeToString(sum[:])
		upload := func(ctx context.Context, name string, body []byte) error {
			var n int
			if _, err := fmt.Sscanf(name, "data/%05d.age", &n); err != nil {
				return err
			}
			part := repository.ObjectPartName(id, n)
			partKey, err := lfs.ObjectPartKey(part)
			if err != nil {
				return err
			}
			o.Parts = append(o.Parts, repository.ObjectPart{Name: part, VersionID: "region-a-only", Size: int64(len(body)), SHA256: store.Checksum(body)})
			return c.Put(ctx, "objects-"+region, partKey, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
		}
		if _, err := repository.Write(ctx, strings.NewReader(objects[key]), recipients, upload, 2048, "object"); err != nil {
			t.Fatal(err)
		}
		index.Objects = append(index.Objects, o)
	}
	data, _ := json.Marshal(index)
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := lfs.ObjectKey("20261126t040000z", name)
		return c.Put(ctx, "repo-"+region, key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	}
	payload, err := repository.Write(ctx, bytes.NewReader(data), recipients, upload, 2048, "bucket-index")
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: kind, DataSet: lfs, Run: "20261126t040000z", Tier: "T0",
		Recipients: []string{f.escrow.Recipient().String()}, Payload: payload, Checks: map[string]string{"objects": fmt.Sprint(len(objects))}}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
}

// A bucket's backup restores offline from either region as its index and its objects, each under its key in a directory
// of the run's, checked against its size and SHA-256; a part whose current version expired into a delete marker, while
// its lock keeps the version, is read all the same.
func TestABucketBackupRestoresAsItsObjects(t *testing.T) {
	objects := map[string]string{"a": "first", "dir/b": strings.Repeat("large ", 1000)}
	for _, region := range []string{"region-a", "region-b"} {
		f := setup(t)
		bucketRun(t, f, region, objects)
		for _, k := range f.srv.Keys("objects-" + region) {
			if strings.HasPrefix(k, "inner/gitlab/lfs/objects/") {
				f.srv.Delete("objects-"+region, k) // the lifecycle's expiry of the current version
				break
			}
		}
		dir := t.TempDir()
		if code := offline.Main(context.Background(), withStores([]string{"restore", "gitlab/lfs", "--bucket", region + "/repo-" + region, "--object-bucket", region + "/objects-" + region, "--to", dir}), f.env); code != 0 {
			t.Fatalf("%s: exit %d: %s", region, code, f.errOut)
		}
		base := filepath.Join(dir, "inner-gitlab-lfs-20261126t040000z")
		for key, body := range objects {
			got, err := os.ReadFile(filepath.Join(base+".objects", filepath.FromSlash(key)))
			if err != nil || string(got) != body {
				t.Fatalf("%s: %s: %v", region, key, err)
			}
		}
		if _, err := os.Stat(base + ".index.json"); err != nil || !strings.Contains(f.out.String(), "2 objects") {
			t.Fatalf("%s: %v; %s", region, err, f.out)
		}
	}
}

// A key that would lead out of the run's directory writes nothing at all, and the restore leaves nothing behind.
func TestABucketBackupWithAKeyOutsideItsDirectoryWritesNothing(t *testing.T) {
	f := setup(t)
	bucketRun(t, f, "region-a", map[string]string{"../escape": "x", "a": "a"})
	dir := t.TempDir()
	if code := offline.Main(context.Background(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-a/repo-region-a", "--object-bucket", "region-a/objects-region-a", "--to", dir}), f.env); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
	if strings.Contains(f.errOut.String(), "escape") {
		t.Fatalf("the key was printed: %s", f.errOut)
	}
}

func TestBucketBackupPreservesKeysThatCollideOnDisk(t *testing.T) {
	checkNumberedRestore(t, map[string]string{"a": "file", "a/b": "nested", "c/": "marker with data", "c/d": "another nested file"})
}

func TestBucketBackupPreservesKeysWithLongComponents(t *testing.T) {
	checkNumberedRestore(t, map[string]string{"prefix/" + strings.Repeat("é", 128) + "/leaf": "nested", "short": "ordinary"})
}

func checkNumberedRestore(t *testing.T, objects map[string]string) {
	t.Helper()
	f := setup(t)
	bucketRun(t, f, "region-a", objects)
	dir := t.TempDir()
	if code := offline.Main(context.Background(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-a/repo-region-a", "--object-bucket", "region-a/objects-region-a", "--to", dir}), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	base := filepath.Join(dir, "inner-gitlab-lfs-20261126t040000z")
	data, err := os.ReadFile(base + ".index.json")
	if err != nil {
		t.Fatal(err)
	}
	var index repository.BucketIndex
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	for i, object := range index.Objects {
		path := filepath.Join(base+".objects", fmt.Sprintf("%08d", i+1))
		got, err := os.ReadFile(path)
		if err != nil || string(got) != objects[object.Key] {
			t.Fatalf("object %d: %q, %v", i+1, got, err)
		}
	}
	if !strings.Contains(f.out.String(), "index order") {
		t.Fatalf("restore omitted the mapping instructions: %s", f.out)
	}
}

func TestBucketRestoreFindsTheIndexedBytesBehindAnotherVersion(t *testing.T) {
	f := setup(t)
	const bucket, objectBucket = "repo-region-b", "objects-region-b"
	bucketRun(t, f, "region-b", map[string]string{"file": "recover this version"})
	for _, key := range f.srv.Keys(objectBucket) {
		if !strings.Contains(key, "/objects/") {
			continue
		}
		object := f.srv.Object(objectBucket, key)
		// Simulate an extra same-length version at a replica, then a delete marker.
		f.srv.Store(objectBucket, key, bytes.Repeat([]byte("x"), len(object.Body)), object.LastModified, nil)
		f.srv.Delete(objectBucket, key)
	}
	dir := t.TempDir()
	if code := offline.Main(t.Context(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-b/" + bucket, "--object-bucket", "region-b/" + objectBucket, "--to", dir}), f.env); code != 0 {
		t.Fatalf("restore failed: %s", f.errOut)
	}
	got, err := os.ReadFile(filepath.Join(dir, "inner-gitlab-lfs-20261126t040000z.objects", "file"))
	if err != nil || string(got) != "recover this version" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestBucketRestoreChecksEncryptedDirectoryMarkers(t *testing.T) {
	f := setup(t)
	const bucket = "repo-region-a"
	bucketRun(t, f, "region-a", map[string]string{"folder/": ""})
	for _, key := range f.srv.Keys("objects-region-a") {
		if strings.Contains(key, "/objects/") {
			f.srv.Object("objects-region-a", key).Body = []byte("corrupt marker")
		}
	}
	dir := t.TempDir()
	if code := offline.Main(t.Context(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-a/" + bucket, "--object-bucket", "region-a/objects-region-a", "--to", dir}), f.env); code != 1 {
		t.Fatal("accepted empty directory marker with a corrupt backing part")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) > 0 {
		t.Fatalf("failed restore left files: %v, %v", files, err)
	}
	if strings.Contains(f.out.String(), "wrote ") {
		t.Fatalf("restore reported writing files that were removed: %s", f.out)
	}
}

func TestDeclaredObjectIndexRestoresAndVerifiesEveryReferencedObject(t *testing.T) {
	const bucket = "repo-region-b"
	f := setup(t)
	bucketRun(t, f, "region-b", map[string]string{"generated/output": "operator data"})
	objectKey := f.srv.Keys("objects-region-b")[0]
	for _, k := range f.srv.Keys(bucket) {
		switch {
		case strings.HasSuffix(k, "/manifest.json"):
			o := f.srv.Object(bucket, k)
			m, err := repository.ReadManifest(o.Body)
			if err != nil {
				t.Fatal(err)
			}
			m.Kind = "operator-procedure"
			body, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			f.srv.Store(bucket, k, body, o.LastModified, nil)
		}
	}
	base := []string{"restore", "gitlab/lfs", "--bucket", "region-b/" + bucket, "--object-bucket", "region-b/objects-region-b"}
	dir := t.TempDir()
	if code := offline.Main(t.Context(), withStores(append(base, "--to", dir)), f.env); code != 0 {
		t.Fatalf("restore: %s", f.errOut)
	}
	got, err := os.ReadFile(filepath.Join(dir, "inner-gitlab-lfs-20261126t040000z.objects", "generated", "output"))
	if err != nil || string(got) != "operator data" {
		t.Fatalf("missing indexed data: %v", err)
	}
	t.Chdir(t.TempDir())
	if code := offline.Main(t.Context(), withStores(append(base, "--verify-only")), f.env); code != 0 {
		t.Fatalf("verify: %s", f.errOut)
	}
	if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
		t.Fatalf("verification wrote to disk: %v %v", files, err)
	}
	f.srv.Object("objects-region-b", objectKey).Body = []byte("damaged")
	if code := offline.Main(t.Context(), withStores(append(base, "--verify-only")), f.env); code != 1 {
		t.Fatal("verification accepted a damaged referenced object")
	}
}

func TestVerificationRejectsUnaccountedManifestReferences(t *testing.T) {
	for _, format := range []string{"bucket-index", "unknown-referenced-format"} {
		t.Run(format, func(t *testing.T) {
			f := setup(t)
			const bucket = "repo-region-b"
			bucketRun(t, f, "region-b", map[string]string{"file": "data"})
			for _, key := range f.srv.Keys(bucket) {
				if !strings.HasSuffix(key, "/manifest.json") {
					continue
				}
				o := f.srv.Object(bucket, key)
				m, err := repository.ReadManifest(o.Body)
				if err != nil {
					t.Fatal(err)
				}
				m.Payload.Format = format
				m.References = []string{repository.NewObjectID()}
				m.ReferencePartCounts = []int{1}
				data, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				f.srv.Store(bucket, key, data, o.LastModified, nil)
			}
			for _, mode := range [][]string{{"--verify-only"}, {"--to", t.TempDir()}} {
				args := append([]string{"restore", "gitlab/lfs", "--bucket", "region-b/" + bucket, "--object-bucket", "region-b/objects-region-b"}, mode...)
				if code := offline.Main(t.Context(), withStores(args), f.env); code != 1 {
					t.Fatalf("accepted inconsistent object inventory during %v", mode)
				}
			}
		})
	}
}

// A run that references objects names where they lie: without --object-bucket for its region the restore fails and
// says which flag is missing, and an --object-bucket of a region no --bucket names is a usage error.
func TestABucketRestoreNamesTheMissingObjectsRepository(t *testing.T) {
	f := setup(t)
	bucketRun(t, f, "region-a", map[string]string{"a": "first"})
	if code := offline.Main(t.Context(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-a/repo-region-a", "--to", t.TempDir()}), f.env); code != 1 ||
		!strings.Contains(f.errOut.String(), "--object-bucket region-a/<bucket>") {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if code := offline.Main(t.Context(), withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-a/repo-region-a", "--object-bucket", "region-b/objects-region-b", "--to", t.TempDir()}), f.env); code != 2 {
		t.Fatalf("an objects repository of another region: exit %d", code)
	}
}

// A signed inventory site's store profile names its objects repository (objectBucket): a bucket run restores from it with
// the site's endpoint and credentials alone, and the same site without objectBucket fails naming the field.
func TestABucketRunRestoresFromASignedInventorySitesObjectsRepository(t *testing.T) {
	f := setup(t)
	bucketRun(t, f, "region-a", map[string]string{"a": "first", "dir/b": "second"})
	var objectReads atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/objects-region-a/") {
			objectReads.Add(1)
		}
		f.srv.Server.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	env := &offline.Env{Now: f.env.Now, Out: io.Discard, Err: f.errOut, Secret: f.env.Secret, Getenv: func(key string) string {
		return map[string]string{"YOINK_STORE_RECOVERY_ACCESS_KEY": "restore", "YOINK_STORE_RECOVERY_SECRET_KEY": "one-day"}[key]
	}, Client: func(region string, endpoint func(string) string, c store.Credentials) *s3.Client {
		client := f.srv.Client(region, c.AccessKey)
		client.Endpoint = endpoint
		client.Creds = c
		client.HTTP = server.Client()
		return client
	}}
	dir := t.TempDir()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	der, _ := x509.MarshalPKIXPublicKey(pub)
	keyFile := filepath.Join(dir, "root.pem")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	restore := func(objects bool) int {
		t.Helper()
		store := map[string]any{"version": 1, "endpoint": server.URL, "region": "region-a", "bucket": "repo-region-a", "addressing": "path", "credentialProfile": "RECOVERY"}
		if objects {
			store["objectBucket"] = "objects-region-a"
		}
		payload, _ := json.Marshal(map[string]any{"version": 1, "issuedAt": "2026-01-01T00:00:00Z", "sites": []map[string]any{{"id": "local", "state": "active", "store": store}}})
		const typ = "application/vnd.yoink.recovery-inventory.v1+json"
		message := append(fmt.Appendf(nil, "DSSEv1 %d %s %d ", len(typ), typ, len(payload)), payload...)
		envelope, _ := json.Marshal(map[string]any{"payloadType": typ, "payload": base64.StdEncoding.EncodeToString(payload),
			"signatures": []map[string]string{{"sig": base64.StdEncoding.EncodeToString(ed25519.Sign(priv, message))}}})
		inventory := filepath.Join(dir, "inventory.json")
		if err := os.WriteFile(inventory, envelope, 0o600); err != nil {
			t.Fatal(err)
		}
		pin := fmt.Sprintf("sha256:%x", sha256.Sum256(payload))
		f.errOut.Reset()
		return offline.Main(t.Context(), []string{"restore", "gitlab/lfs", "--inventory", inventory, "--inventory-key", keyFile, "--inventory-digest", pin,
			"--cluster", lfs.Cluster, "--to", filepath.Join(dir, fmt.Sprint(objects))}, env)
	}
	_ = os.MkdirAll(filepath.Join(dir, "false"), 0o700)
	if code := restore(false); code != 1 || !strings.Contains(f.errOut.String(), "the objects repository of region-a is not named") || objectReads.Load() != 0 {
		t.Fatalf("without objectBucket: exit %d: %s", code, f.errOut)
	}
	_ = os.MkdirAll(filepath.Join(dir, "true"), 0o700)
	if code := restore(true); code != 0 {
		t.Fatalf("with objectBucket: exit %d: %s", code, f.errOut)
	}
	for key, want := range map[string]string{"a": "first", "dir/b": "second"} {
		got, err := os.ReadFile(filepath.Join(dir, "true", "inner-gitlab-lfs-20261126t040000z.objects", filepath.FromSlash(key)))
		if err != nil || string(got) != want {
			t.Fatalf("%s: %q %v", key, got, err)
		}
	}
	// the objects came through the site's endpoint, from its objects repository's own path
	if objectReads.Load() == 0 {
		t.Fatal("no request reached the site's objects repository")
	}
}
