package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

const setSource = "blobs-src"

// objectSetSeal is a seal of web-app's procedure DataSet orders whose capture wrote the inventory objects.json of the
// object set "blobs", whose versions lie in the versioned bucket blobs-src, read with a read-only key.
type objectSetSeal struct {
	p     *platform
	clock *clock
	point string
}

func newObjectSetSeal(t *testing.T) *objectSetSeal {
	t.Helper()
	p, point := sealPlatform(t)
	c := &clock{t: time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)}
	p.srv.Now, p.server.Now = c.now, c.now
	p.srv.Secrets["reader"] = "reader-secret"
	p.srv.Secrets["app"] = "app-secret"
	p.srv.AddBucket(setSource, "region-a", 0, map[string][]string{
		"app":    {s3test.Put, s3test.Get, s3test.List, s3test.ListVersions, s3test.GetVersion},
		"reader": {s3test.Get, s3test.List, s3test.ListVersions, s3test.GetVersion},
	})
	return &objectSetSeal{p: p, clock: c, point: point}
}

type inventoryEntry struct {
	Key       string `json:"key"`
	VersionID string `json:"versionId"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256,omitempty"`
}

// put writes an object of the source as its app does and returns its inventory entry.
func (s *objectSetSeal) put(t *testing.T, key, body string) inventoryEntry {
	t.Helper()
	return s.putWith(t, key, body, nil)
}

// putWith writes an object of the source with headers, such as its metadata, and returns its inventory entry.
func (s *objectSetSeal) putWith(t *testing.T, key, body string, headers map[string]string) inventoryEntry {
	t.Helper()
	c := s.p.srv.Client("region-a", "app")
	if err := c.Put(context.Background(), setSource, key, []byte(body), headers); err != nil {
		t.Fatal(err)
	}
	versions, err := c.ListVersions(context.Background(), setSource, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions {
		if v.Key == key && v.Latest {
			return inventoryEntry{Key: key, VersionID: v.VersionID, Size: int64(len(body))}
		}
	}
	t.Fatalf("no version of %s", key)
	return inventoryEntry{}
}

func (s *objectSetSeal) inventory(t *testing.T, entries ...inventoryEntry) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"objects": entries})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.point, "objects.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (s *objectSetSeal) seal(t *testing.T) (worker.Sealed, error) {
	t.Helper()
	return s.sealWith(t, func(*worker.Job) {})
}

// sealWith seals as seal does, with the Job changed first.
func (s *objectSetSeal) sealWith(t *testing.T, change func(*worker.Job)) (worker.Sealed, error) {
	t.Helper()
	job := s.p.job(t, "web-app-seal")
	job.DataSet, job.Now = "orders", s.clock.now
	change(job)
	return job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: s.point, Catalog: []byte(`{"version":1}`),
		Evidence: []procedure.Input{evidenceOf(t, s.point, "objects.json")},
		ObjectSets: []worker.ObjectSet{{
			Artifact: "blobs", Inventory: "objects.json",
			Source: worker.BucketSource{Endpoint: s.p.srv.URL, Region: "region-a", Bucket: setSource, AccessKey: "reader", SecretKey: "reader-secret"},
		}},
	})
}

// sealedPoint reads the newest point: its manifest and its archive's entries in their order.
func (s *objectSetSeal) sealedPoint(t *testing.T) (*repository.Manifest, []string, map[string][]byte) {
	t.Helper()
	backups := repository.Catalog(objects(s.p.srv, siteABackups))[repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}]
	if len(backups) == 0 {
		t.Fatal("no point")
	}
	dir := backups[len(backups)-1].Dir
	m, err := repository.ReadManifest(s.p.srv.Object(siteABackups, dir+"manifest.json").Body)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	get := func(_ context.Context, name string) ([]byte, error) {
		return s.p.srv.Object(siteABackups, dir+name).Body, nil
	}
	if err := repository.Fetch(context.Background(), get, m, &out, s.p.escrow); err != nil {
		t.Fatal(err)
	}
	var order []string
	files := map[string][]byte{}
	r := tar.NewReader(&out)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(r)
		order, files[h.Name] = append(order, h.Name), b
	}
	return m, order, files
}

// objectParts are the object sets' parts in the objects repository, without the points' chunks.
func objectParts(s *objectSetSeal) []string {
	chunks := chunkIDs(s.p)
	var parts []string
	for _, k := range s.p.srv.Keys(siteAObjects) {
		if id, ok := repository.ObjectIDOf(k); ok && repository.IsObjectKey(k) && !chunks[id] {
			parts = append(parts, k)
		}
	}
	return parts
}

// chunkIDs are the IDs of the chunks every point of the data set references.
func chunkIDs(p *platform) map[string]bool {
	out := map[string]bool{}
	for _, b := range repository.Catalog(objects(p.srv, siteABackups))[repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}] {
		m, err := repository.ReadManifest(p.srv.Object(siteABackups, b.Dir+"manifest.json").Body)
		if err != nil {
			continue
		}
		get := func(_ context.Context, name string) ([]byte, error) {
			return p.srv.Object(siteABackups, b.Dir+name).Body, nil
		}
		var archive bytes.Buffer
		if repository.Fetch(context.Background(), get, m, &archive, p.escrow) != nil {
			continue
		}
		if _, x, err := repository.ReadPointIndexes(&archive, m.Checks); err == nil && x != nil {
			for _, c := range x.Chunks {
				out[c.ID] = true
			}
		}
	}
	return out
}

// setReferences is how many objects of its object sets a manifest references, besides its chunks.
func setReferences(m *repository.Manifest) int {
	n, _ := strconv.Atoi(m.Checks["chunkCount"])
	return len(m.References) - n
}

func TestASealStoresTheInventoriedVersionsOfAnObjectSetAndIndexesThemInThePoint(t *testing.T) {
	s := newObjectSetSeal(t)
	a := s.put(t, "docs/a.bin", strings.Repeat("a", 2500)) // three parts of 1000 bytes
	b := s.put(t, "b.bin", "bee")
	sum := sha256.Sum256([]byte("bee"))
	b.SHA256 = hex.EncodeToString(sum[:])
	s.put(t, "docs/a.bin", "a later version the inventory does not name")
	s.inventory(t, a, b)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	m, order, files := s.sealedPoint(t)
	if len(order) < 2 || order[0] != "catalog.json" || order[1] != "objectsets/blobs.json" {
		t.Fatalf("the object index must follow the catalog, so the next seal reads it from the first parts: %v", order)
	}
	raw := files["objectsets/blobs.json"]
	if m.Checks["objectset/blobs"] != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		t.Fatal("the manifest must vouch for the object index")
	}
	var index repository.BucketIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	if index.Bucket != setSource || len(index.Objects) != 2 {
		t.Fatalf("index %+v", index)
	}
	byKey := map[string]repository.BucketObject{}
	for _, o := range index.Objects {
		byKey[o.Key] = o
	}
	got := byKey["docs/a.bin"]
	want := sha256.Sum256([]byte(strings.Repeat("a", 2500)))
	if got.SourceVersion != a.VersionID || got.Size != 2500 || got.SHA256 != hex.EncodeToString(want[:]) || len(got.Parts) != 3 || got.StoredAt.IsZero() {
		t.Fatalf("the exact inventoried version, hashed by the seal: %+v", got)
	}
	if setReferences(m) != 2 || len(m.ReferencePartCounts) != len(m.References) || m.Checks["objects"] != "2" || m.Checks["stored"] != "2" {
		t.Fatalf("manifest references %v %v checks %v", m.References, m.ReferencePartCounts, m.Checks)
	}
	if n := len(objectParts(s)); n != 4 {
		t.Fatalf("want 4 parts in the objects repository, got %d", n)
	}
	for _, k := range s.p.srv.Keys(siteABackups) {
		if repository.IsObjectKey(k) {
			t.Fatalf("an object part in the backups' repository: %s", k)
		}
	}
	// the escrow key reads the stored version back
	var whole bytes.Buffer
	for _, part := range got.Parts {
		o := s.p.srv.Version(siteAObjects, "steel/web-app/orders/"+part.Name, part.VersionID)
		if o == nil {
			t.Fatalf("part %s missing", part.Name)
		}
		plain, err := repository.Open(o.Body, s.p.escrow)
		if err != nil {
			t.Fatal(err)
		}
		whole.Write(plain)
	}
	if whole.String() != strings.Repeat("a", 2500) {
		t.Fatal("the stored copy is not the inventoried version")
	}
}

func TestALaterSealReusesACopyOnlyWithinTheReuseWindow(t *testing.T) {
	s := newObjectSetSeal(t)
	a := s.put(t, "a.bin", "alpha")
	s.inventory(t, a)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	s.clock.t = s.clock.t.AddDate(0, 0, repository.ReuseDays).Add(-repository.ReuseMargin - 2*time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectParts(s)); n != 1 {
		t.Fatalf("a copy within the window is reused, got %d parts", n)
	}
	m, _, _ := s.sealedPoint(t)
	if m.Checks["stored"] != "0" || setReferences(m) != 1 {
		t.Fatalf("checks %v refs %v", m.Checks, m.References)
	}
	s.clock.t = s.clock.t.Add(3 * time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectParts(s)); n != 2 {
		t.Fatalf("a copy older than the window is stored again, got %d parts", n)
	}
}

func TestASealRefusesAnInventoryItsSourceContradicts(t *testing.T) {
	for name, change := range map[string]func(*inventoryEntry){
		"size":   func(e *inventoryEntry) { e.Size++ },
		"sha256": func(e *inventoryEntry) { e.SHA256 = strings.Repeat("0", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newObjectSetSeal(t)
			e := s.put(t, "a.bin", "alpha")
			change(&e)
			s.inventory(t, e)
			_, err := s.seal(t)
			if failure.ClassOf(err) != failure.VerifyMismatch {
				t.Fatalf("want a VerifyMismatch, got %v", err)
			}
			for _, k := range s.p.srv.Keys(siteABackups) {
				if filepath.Base(k) == repository.ManifestName {
					t.Fatal("a refused point must leave no manifest")
				}
			}
		})
	}
}

func TestASealRefusesAnInvalidInventory(t *testing.T) {
	for name, raw := range map[string]string{
		"duplicate key":            `{"objects":[{"key":"a","versionId":"v1","size":1},{"key":"a","versionId":"v2","size":1}]}`,
		"no version":               `{"objects":[{"key":"a","size":1}]}`,
		"empty key":                `{"objects":[{"key":"","versionId":"v1","size":1}]}`,
		"negative size":            `{"objects":[{"key":"a","versionId":"v1","size":-1}]}`,
		"bad sha256":               `{"objects":[{"key":"a","versionId":"v1","size":1,"sha256":"xyz"}]}`,
		"unknown field":            `{"objects":[{"key":"a","versionId":"v1","size":1,"etag":"x"}]}`,
		"no objects":               `{}`,
		"concatenated inventories": `{"objects":[]} {"objects":[{"key":"a","versionId":"v1","size":1}]}`,
		"unfinished append":        `{"objects":[]} {`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newObjectSetSeal(t)
			if err := os.WriteFile(filepath.Join(s.point, "objects.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.seal(t); err == nil {
				t.Fatal("sealed an invalid inventory")
			}
		})
	}
}

func TestAFetchHandsOverAPointsObjectIndexesCheckedAgainstItsManifest(t *testing.T) {
	s := newObjectSetSeal(t)
	s.inventory(t, s.put(t, "a.bin", "alpha"))
	sealed, err := s.seal(t)
	if err != nil {
		t.Fatal(err)
	}
	s.p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch"}
	s.p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	job := s.p.job(t, "web-app-fetch")
	job.DataSet = "orders"
	dir, out := t.TempDir(), t.TempDir()
	if _, err := job.Fetch(context.Background(), worker.FetchInput{Point: sealed.Point, Dir: dir, Out: out}); err != nil {
		t.Fatal(err)
	}
	m, _, files := s.sealedPoint(t)
	got, err := os.ReadFile(filepath.Join(out, "objectsets", "blobs.json"))
	if err != nil || !bytes.Equal(got, files["objectsets/blobs.json"]) || repository.Digest(got) != m.Checks["objectset/blobs"] {
		t.Fatalf("the object index must reach the fetch's output as sealed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objectsets")); err == nil {
		t.Fatal("an object index is no point file")
	}
}

func TestTheSealAccountReadsOnlyItsDataSetsNewestPoint(t *testing.T) {
	s := newObjectSetSeal(t)
	s.inventory(t, s.put(t, "a.bin", "alpha"))
	sealed, err := s.seal(t)
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range []map[string]string{
		{"dataSet": "orders", "point": sealed.Point},
		{"dataSet": "web-app-postgresql"},
	} {
		if code, body := call(t, s.p, "web-app-seal", "/v1/read", req); code == http.StatusOK {
			t.Fatalf("the seal account read %v: %s", req, body)
		}
	}
}

// An object written before its bucket's versioning was enabled has the version "null", which a later write while
// versioning is suspended replaces in place. The seal stores it like any exact version and reuses its copy only while
// the object's Last-Modified is the one the copy recorded; one that changed from its inventory fails the seal.
func TestASealStoresANullVersionAndReusesItOnlyWhileUnchanged(t *testing.T) {
	s := newObjectSetSeal(t)
	s.p.srv.StoreUnversioned(setSource, "old.bin", []byte("written before versioning"), s.clock.t.Add(-48*time.Hour))
	null := inventoryEntry{Key: "old.bin", VersionID: "null", Size: int64(len("written before versioning"))}
	s.inventory(t, null)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	_, _, files := s.sealedPoint(t)
	var index repository.BucketIndex
	if err := json.Unmarshal(files["objectsets/blobs.json"], &index); err != nil || len(index.Objects) != 1 || index.Objects[0].SourceVersion != "null" {
		t.Fatalf("the null version must be indexed as such: %+v %v", index, err)
	}
	s.clock.t = s.clock.t.Add(4 * time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectParts(s)); n != 1 {
		t.Fatalf("an unchanged null version is reused, got %d parts", n)
	}
	// rewritten in place, at the same size: the copy is not the object any more
	s.p.srv.StoreUnversioned(setSource, "old.bin", []byte("WRITTEN BEFORE VERSIONING"), s.clock.t.Add(-time.Hour))
	s.clock.t = s.clock.t.Add(4 * time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectParts(s)); n != 2 {
		t.Fatalf("a rewritten null version is stored again, got %d parts", n)
	}
	_, _, files = s.sealedPoint(t)
	_ = json.Unmarshal(files["objectsets/blobs.json"], &index)
	o := index.Objects[0]
	plain, err := repository.Open(s.p.srv.Version(siteAObjects, "steel/web-app/orders/"+o.Parts[0].Name, o.Parts[0].VersionID).Body, s.p.escrow)
	if err != nil || string(plain) != "WRITTEN BEFORE VERSIONING" {
		t.Fatalf("the new copy must hold the rewritten object: %q %v", plain, err)
	}
	// rewritten to another size than the inventory says
	s.p.srv.StoreUnversioned(setSource, "old.bin", []byte("shorter"), s.clock.t)
	s.clock.t = s.clock.t.Add(4 * time.Hour)
	if _, err := s.seal(t); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("a null version that differs from its inventory must fail the seal as VerifyMismatch, got %v", err)
	}
}
