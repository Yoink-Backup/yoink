package worker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// sampleSet is an object set with every form a restore test's sample must carry: keys that start with @, keys with
// percent-encoded bytes, a nested key, an object of several parts (the test's part size is 1000 bytes), objects with
// metadata and an empty object, among plain objects the sample need not carry.
func sampleSet() []sourceObject {
	objects := []sourceObject{
		{key: "@scope/package/-/package-1.0.0.tgz", body: "tarball"},
		{key: "v2/library%2Fredis/manifests/sha256%3Aabc", body: "manifest"},
		{key: "blobs/big.bin", body: strings.Repeat("0123456789", 250)},
		{key: "blobs/bigger.bin", body: strings.Repeat("abcdefghij", 400)},
		{key: "typed.json", body: `{"a":1}`, headers: map[string]string{"Content-Type": "application/json", "X-Amz-Meta-Origin": "build 7"}},
		{key: "empty.marker", body: ""},
	}
	for i := range 40 {
		objects = append(objects, sourceObject{key: fmt.Sprintf("plain/%02d.bin", i), body: strings.Repeat("p", 100+i)})
	}
	return objects
}

// index reads the fetched point's object index of the set blobs.
func (m *materialized) index(t *testing.T) repository.BucketIndex {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(m.out, repository.ObjectSetEntry("blobs")))
	var index repository.BucketIndex
	if err != nil || json.Unmarshal(raw, &index) != nil {
		t.Fatal(err)
	}
	return index
}

func TestASealKeepsEachObjectsMetadataInTheIndex(t *testing.T) {
	m := fetchObjects(t, sampleSet())
	for _, o := range m.index(t).Objects {
		if o.Key == "typed.json" && (o.Metadata["content-type"] != "application/json" || o.Metadata["x-amz-meta-origin"] != "build 7") {
			t.Fatalf("metadata %v", o.Metadata)
		}
	}
}

func TestARestoreTestsSampleCarriesEveryFormOfTheSetAndIsTheSameEachTime(t *testing.T) {
	index := fetchObjects(t, sampleSet()).index(t).Objects
	bounds := worker.Sample{MaxObjects: 3, MaxBytes: 300}
	sample := worker.ChooseSample(index, bounds)
	if again := worker.ChooseSample(index, bounds); !slices.Equal(sample, again) {
		t.Fatalf("two samples of one set differ: %v %v", sample, again)
	}
	keys := map[string]bool{}
	for _, i := range sample {
		keys[index[i].Key] = true
	}
	for _, want := range []string{"@scope/package/-/package-1.0.0.tgz", "v2/library%2Fredis/manifests/sha256%3Aabc", "typed.json", "empty.marker"} {
		if !keys[want] {
			t.Errorf("the sample lacks %s: %v", want, slices.Sorted(maps.Keys(keys)))
		}
	}
	// of the objects of several parts, the smallest one
	if !keys["blobs/big.bin"] || keys["blobs/bigger.bin"] {
		t.Errorf("the sample's object of several parts: %v", slices.Sorted(maps.Keys(keys)))
	}
	plain := 0
	for k := range keys {
		if strings.HasPrefix(k, "plain/") {
			plain++
		}
	}
	if plain == 0 || len(sample) >= len(index) {
		t.Fatalf("the sample fills up with plain objects within its bounds: %d of %d", len(sample), len(index))
	}
}

func TestARestoreTestChecksEveryObjectAndWritesOnlyItsSampleIntoTheTarget(t *testing.T) {
	m := fetchObjects(t, sampleSet())
	target := m.target()
	written := filepath.Join(t.TempDir(), "written.json")
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target,
		Inventory: filepath.Join(m.dir, "objects.json"), Sample: &worker.Sample{MaxObjects: 3, MaxBytes: 300}, Written: written})
	if err != nil {
		t.Fatal(err)
	}
	index := m.index(t).Objects
	var all int64
	for _, o := range index {
		all += o.Size
	}
	if done.Verified != len(index) || done.VerifiedBytes != all || !done.Sampled {
		t.Fatalf("every object is checked: %+v of %d objects, %d bytes", done, len(index), all)
	}
	keys := m.s.p.srv.Keys(targetBucket)
	if done.Written != len(keys) || done.Written >= len(index) || done.Written == 0 {
		t.Fatalf("only the sample is written: %+v, the target holds %d", done, len(keys))
	}
	if o := m.s.p.srv.Object(targetBucket, "typed.json"); o == nil || o.Metadata["content-type"] != "application/json" || o.Metadata["x-amz-meta-origin"] != "build 7" {
		t.Fatalf("the sample's object with metadata: %+v", o)
	}
	// the verify steps read what the step wrote: an inventory of the sample in the capture's format
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Objects []inventoryEntry `json:"objects"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	var listedKeys []string
	for _, e := range listed.Objects {
		listedKeys = append(listedKeys, e.Key)
		if o := m.s.p.srv.Object(targetBucket, e.Key); o == nil || int64(len(o.Body)) != e.Size || e.SHA256 == "" || e.VersionID == "" {
			t.Errorf("listed object %s is not in the target as listed", e.Key)
		}
	}
	if !slices.Equal(listedKeys, keys) {
		t.Fatalf("listed %v, the target holds %v", listedKeys, keys)
	}
}

func TestARestoreTestFailsAnObjectOutsideItsSampleThatDiffers(t *testing.T) {
	m := fetchObjects(t, sampleSet())
	index := m.index(t).Objects
	bounds := worker.Sample{MaxObjects: 1, MaxBytes: 1}
	sampled := map[int]bool{}
	for _, i := range worker.ChooseSample(index, bounds) {
		sampled[i] = true
	}
	victim := slices.IndexFunc(index, func(o repository.BucketObject) bool { return strings.HasPrefix(o.Key, "plain/") })
	for sampled[victim] {
		victim++
	}
	part := index[victim].Parts[0]
	m.s.p.srv.Version(siteAObjects, "steel/web-app/orders/"+part.Name, part.VersionID).Body = []byte("age-encryption.org/v1 tampered")
	_, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target(), Sample: &bounds})
	if failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("an object outside the sample that differs: %v", err)
	}
}

func TestAMaterializeFailsASetThatLacksAnInventoriedObject(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha", "b.bin": "beta"})
	inventory := filepath.Join(m.dir, "objects.json")
	raw, err := os.ReadFile(inventory)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Objects []inventoryEntry `json:"objects"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Objects = append(doc.Objects, inventoryEntry{Key: "c.bin", VersionID: "v9", Size: 1})
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inventory, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target(), Inventory: inventory,
		Sample: &worker.Sample{MaxObjects: 10, MaxBytes: 1 << 20}})
	if failure.ClassOf(err) != failure.VerifyMismatch || !strings.Contains(err.Error(), "1 missing") {
		t.Fatalf("a set that lacks an inventoried object: %v", err)
	}
}

func TestARestoreKeepsEachObjectsMetadataInItsTarget(t *testing.T) {
	m := fetchObjects(t, []sourceObject{
		{key: "small.json", body: "{}", headers: map[string]string{"Content-Type": "application/json", "Cache-Control": "no-cache"}},
		{key: "large.bin", body: strings.Repeat("x", 2500), headers: map[string]string{"Content-Type": "application/octet-stream", "X-Amz-Meta-Layer": "1"}},
	})
	if _, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target()}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]map[string]string{
		"small.json": {"content-type": "application/json", "cache-control": "no-cache"},
		"large.bin":  {"content-type": "application/octet-stream", "x-amz-meta-layer": "1"},
	} {
		if o := m.s.p.srv.Object(targetBucket, key); o == nil || !maps.Equal(o.Metadata, want) {
			t.Errorf("%s: %+v", key, o)
		}
	}
}

// An into writes the whole set into a bucket of an existing store, which must be empty: its key may create no bucket,
// and a store that holds objects already is no target.
func TestAnIntoWritesTheWholeSetIntoAnExistingEmptyBucketOnly(t *testing.T) {
	m := fetchObjects(t, sampleSet())
	target := m.target()
	m.s.p.srv.Creators = nil
	m.s.p.srv.AddBucket(targetBucket, "local", 0, map[string][]string{"target": {s3test.Put, s3test.Get, s3test.List}})
	in := worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target, ExistingEmpty: true,
		Inventory: filepath.Join(m.dir, "objects.json"), Written: filepath.Join(t.TempDir(), "written.json")}
	done, err := m.job.Materialize(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if index := m.index(t).Objects; done.Written != len(index) || len(m.s.p.srv.Keys(targetBucket)) != len(index) || done.Sampled {
		t.Fatalf("the whole set: %+v", done)
	}
	in.Written = filepath.Join(t.TempDir(), "again.json")
	if _, err := m.job.Materialize(context.Background(), in); failure.ClassOf(err) != failure.InvalidDeclaration || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("a bucket that holds objects already: %v", err)
	}
}

// countingTransport counts the requests to each path.
type countingTransport struct {
	mu    sync.Mutex
	paths map[string]int
	base  http.RoundTripper
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.paths[r.URL.Path]++
	c.mu.Unlock()
	return c.base.RoundTrip(r)
}

// A drill reads every object of a set: it asks the broker for the read grants of many objects at once, not one call
// per object, since each call costs the broker a check of the open Restore and a read of the point's manifest.
func TestAMaterializeAsksTheBrokerForManyObjectsReadGrantsAtOnce(t *testing.T) {
	m := fetchObjects(t, sampleSet())
	counter := &countingTransport{paths: map[string]int{}, base: m.job.Broker.HTTP.Transport}
	if counter.base == nil {
		counter.base = http.DefaultTransport
	}
	m.job.Broker.HTTP = &http.Client{Transport: counter}
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target(),
		Sample: &worker.Sample{MaxObjects: 3, MaxBytes: 300}})
	if err != nil {
		t.Fatal(err)
	}
	if calls := counter.paths["/v1/objects"]; calls > 4 || done.Verified < 40 {
		t.Fatalf("%d objects took %d calls for their read grants", done.Verified, calls)
	}
}
