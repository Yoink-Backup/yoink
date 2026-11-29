package worker_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

const targetBucket = "replay"

// materialized is a sealed point with an object set, fetched for an open Restore: the fetch's output and the fetch
// account's job.
type materialized struct {
	s     *objectSetSeal
	point string
	out   string
	dir   string // the fetched point's files, the capture's inventory objects.json among them
	job   *worker.Job
}

// sourceObject is an object of the source with the headers its app wrote it with.
type sourceObject struct {
	key, body string
	headers   map[string]string
}

// fetchObjectSet seals the given objects of the source as the point's object set "blobs" and fetches the point.
func fetchObjectSet(t *testing.T, objects map[string]string) *materialized {
	t.Helper()
	var list []sourceObject
	for k, v := range objects {
		list = append(list, sourceObject{key: k, body: v})
	}
	return fetchObjects(t, list)
}

// fetchObjects seals the given objects of the source, written with their headers, as the point's object set "blobs"
// and fetches the point.
func fetchObjects(t *testing.T, objects []sourceObject) *materialized {
	t.Helper()
	return fetchObjectsInParts(t, objects, 0)
}

// fetchObjectsInParts is fetchObjects with the broker's part size, or the test platform's 1000 bytes for 0.
func fetchObjectsInParts(t *testing.T, objects []sourceObject, partSize int) *materialized {
	t.Helper()
	s := newObjectSetSeal(t)
	if partSize > 0 {
		s.p.server.Config.PartSize = partSize
	}
	var entries []inventoryEntry
	for _, o := range objects {
		entries = append(entries, s.putWith(t, o.key, o.body, o.headers))
	}
	s.inventory(t, entries...)
	sealed, err := s.seal(t)
	if err != nil {
		t.Fatal(err)
	}
	s.p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch", "web-app-seal": "web-app/yoink-seal"}
	s.p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	job := s.p.job(t, "web-app-fetch")
	job.DataSet, job.Now = "orders", s.clock.now
	out, dir := t.TempDir(), t.TempDir()
	if _, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: dir, Out: out}); err != nil {
		t.Fatal(err)
	}
	return &materialized{s: s, point: sealed.Point, out: out, dir: dir, job: job}
}

// target is a fresh recovery target's object store: its bucket does not exist until the materialize step creates it.
func (m *materialized) target() *worker.BucketSource {
	m.s.p.srv.Secrets["target"] = "target-secret"
	m.s.p.srv.CreateRegion, m.s.p.srv.Creators = "local", map[string]bool{"target": true}
	return &worker.BucketSource{Endpoint: m.s.p.srv.URL, Region: "local", Bucket: targetBucket, AccessKey: "target", SecretKey: "target-secret"}
}

var setObjects = map[string]string{
	"a.bin":            "alpha",
	"dir/sub/big.bin":  strings.Repeat("0123456789", 350), // several parts of the test's 1000 bytes
	"dir/empty.marker": "",
}

func TestAMaterializeWritesAnObjectSetUnderItsKeysIntoADirectory(t *testing.T) {
	m := fetchObjectSet(t, setObjects)
	dir := t.TempDir()
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var size int64
	for key, body := range setObjects {
		got, err := os.ReadFile(filepath.Join(dir, key))
		if err != nil || string(got) != body {
			t.Errorf("%s: %v, %d bytes", key, err, len(got))
		}
		size += int64(len(body))
	}
	if done.Written != len(setObjects) || done.WrittenBytes != size || done.Verified != len(setObjects) || done.VerifiedBytes != size {
		t.Fatalf("result %+v", done)
	}
}

func TestAMaterializeCreatesItsTargetBucketAndWritesAnObjectSetUnderItsKeysIntoIt(t *testing.T) {
	m := fetchObjectSet(t, setObjects)
	target := m.target()
	if _, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target}); err != nil {
		t.Fatal(err)
	}
	for key, body := range setObjects {
		o := m.s.p.srv.Object(targetBucket, key)
		if o == nil || !bytes.Equal(o.Body, []byte(body)) {
			t.Errorf("%s is not in the target as captured", key)
		}
	}
	// it never writes over a key: a second run fails
	if _, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target}); err == nil {
		t.Fatal("a materialize wrote over the target's objects")
	}
}

func TestAMaterializeRefusesAKeyThatIsNoRelativePath(t *testing.T) {
	for _, key := range []string{"../escape", "/abs", "a//b", "a/./b", "a/.."} {
		if worker.SafeObjectPath(key) {
			t.Errorf("%q passed as a relative path", key)
		}
	}
	m := fetchObjectSet(t, map[string]string{"ok/../../escape": "x"})
	dir := t.TempDir()
	_, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: dir})
	if err == nil || failure.ClassOf(err) != failure.InvalidDeclaration {
		t.Fatalf("an unsafe key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); err == nil {
		t.Fatal("a key escaped the directory")
	}
}

func TestAMaterializeFailsAChangedObjectAsAMismatch(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	raw, err := os.ReadFile(filepath.Join(m.out, repository.ObjectSetEntry("blobs")))
	var index repository.BucketIndex
	if err != nil || json.Unmarshal(raw, &index) != nil {
		t.Fatal(err)
	}
	part := index.Objects[0].Parts[0]
	m.s.p.srv.Version(siteAObjects, "steel/web-app/orders/"+part.Name, part.VersionID).Body = []byte("age-encryption.org/v1 tampered")
	dir := t.TempDir()
	_, err = m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: dir})
	if failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("a changed object: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "a.bin")); err == nil {
		t.Fatal("a changed object's file was left behind")
	}
}

func TestAMaterializeRefusesAnIndexItsManifestDoesNotVouchFor(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	path := filepath.Join(m.out, repository.ObjectSetEntry("blobs"))
	if err := os.WriteFile(path, []byte(`{"bucket":"blobs-src","objects":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: t.TempDir()})
	if failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("a changed index: %v", err)
	}
}

func TestTheFetchAccountReadsOnlyTheObjectsOfThePointItsRestoreAsksFor(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	mf, _, _ := m.s.sealedPoint(t)
	part := repository.ObjectPartName(mf.References[0], 0)
	ok := map[string]any{"dataSet": "orders", "point": m.point, "objects": []map[string]string{{"name": part, "versionId": "v"}}}
	if code, body := call(t, m.s.p, "web-app-fetch", "/v1/objects", ok); code != http.StatusOK {
		t.Fatalf("a referenced part: %d %s", code, body)
	}
	for name, req := range map[string]map[string]any{
		"no point":        {"dataSet": "orders", "objects": []map[string]string{{"name": part, "versionId": "v"}}},
		"another object":  {"dataSet": "orders", "point": m.point, "objects": []map[string]string{{"name": repository.ObjectPartName(repository.NewObjectID(), 0), "versionId": "v"}}},
		"a part too many": {"dataSet": "orders", "point": m.point, "objects": []map[string]string{{"name": repository.ObjectPartName(mf.References[0], mf.ReferencePartCounts[0]), "versionId": "v"}}},
		"no open restore": {"dataSet": "orders", "point": "sha256:" + strings.Repeat("0", 64), "objects": []map[string]string{{"name": part, "versionId": "v"}}},
	} {
		if code, body := call(t, m.s.p, "web-app-fetch", "/v1/objects", req); code == http.StatusOK {
			t.Errorf("%s: granted %s", name, body)
		}
	}
	if code, _ := call(t, m.s.p, "web-app-seal", "/v1/objects", ok); code == http.StatusOK {
		t.Error("the seal account read a point's objects")
	}
}

// A work/<name> destination is a directory no earlier step made: the materialize makes it. A second run into it fails
// on the first existing file, and its error names no key, which may hold data.
func TestAMaterializeMakesItsDirectoryAndNamesNoKeyInItsErrors(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"customer-4711/invoice.pdf": "pdf"})
	dir := filepath.Join(t.TempDir(), "work", "blobs")
	in := worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: dir}
	if _, err := m.job.Materialize(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "customer-4711", "invoice.pdf")); err != nil || string(got) != "pdf" {
		t.Fatalf("%q %v", got, err)
	}
	_, err := m.job.Materialize(context.Background(), in)
	if err == nil || strings.Contains(err.Error(), "customer-4711") || strings.Contains(err.Error(), "invoice") {
		t.Fatalf("a second run must fail without naming the key: %v", err)
	}
}
