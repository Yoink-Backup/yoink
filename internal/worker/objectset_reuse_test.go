package worker_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
)

// manyObjects puts n small objects into the source, one part each, and inventories them.
func manyObjects(t *testing.T, s *objectSetSeal, n int) {
	t.Helper()
	var entries []inventoryEntry
	for i := range n {
		entries = append(entries, s.put(t, fmt.Sprintf("o/%03d.bin", i), fmt.Sprintf("object %d", i)))
	}
	s.inventory(t, entries...)
}

// unseal removes the newest point's run from the backups repository, as if the seal had stopped before its manifest:
// what it stored in the objects repository stays.
func unseal(s *objectSetSeal) {
	for _, k := range s.p.srv.Keys(siteABackups) {
		s.p.srv.Delete(siteABackups, k)
	}
}

// objectRecords are the objects repository's records of complete stored objects.
func objectRecords(s *objectSetSeal) []string {
	var out []string
	for _, k := range s.p.srv.Keys(siteAObjects) {
		if strings.HasSuffix(k, "/record.age") {
			out = append(out, k)
		}
	}
	return out
}

// An object set's parts, and each object's record, are granted a batch at a time, not one request per part.
func TestASealAsksForItsObjectSetsGrantsInBatches(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 20)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectParts(s)); n != 20 {
		t.Fatalf("%d parts stored", n)
	}
	if len(objectRecords(s)) != 20 {
		t.Fatalf("each stored object has its record: %v", objectRecords(s))
	}
	if single := s.p.calls["/v1/upload"]; single >= 20 {
		t.Fatalf("%d single grants for 20 objects", single)
	}
	if batched := s.p.calls["/v1/uploads"]; batched == 0 || batched >= 40 {
		t.Fatalf("%d batched requests for 20 objects and their records", batched)
	}
}

// A seal that stopped before its manifest left complete objects behind: the next attempt references them instead of
// storing them again.
func TestARetryReusesTheObjectsAnUnsealedAttemptStored(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 3)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	unseal(s)
	s.clock.t = s.clock.t.Add(time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	// the unsealed attempt's chunks of its archive stay unreferenced; its objects' records prove what it stored
	if n := len(objectRecords(s)); n != 3 {
		t.Fatalf("the retry stored the objects again: %d records", n)
	}
	m, _, files := s.sealedPoint(t)
	if m.Checks["stored"] != "0" || setReferences(m) != 3 {
		t.Fatalf("checks %v refs %v", m.Checks, m.References)
	}
	if !strings.Contains(string(files["objectsets/blobs.json"]), "o/002.bin") {
		t.Fatal("the point indexes the reused objects")
	}
}

// An object whose parts an attempt wrote without its record, which it writes last, is no complete copy: the retry
// stores it anew under another ID instead of trusting or colliding with those parts.
func TestARetryStoresAnObjectWithoutItsRecordAnew(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 3)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	unseal(s)
	s.p.srv.Delete(siteAObjects, objectRecords(s)[0])
	s.clock.t = s.clock.t.Add(time.Hour)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if n := len(objectRecords(s)); n != 3 {
		t.Fatalf("the incomplete object is stored once more and the others reused: %d records", n)
	}
	m, _, _ := s.sealedPoint(t)
	if m.Checks["stored"] != "1" || setReferences(m) != 3 {
		t.Fatalf("checks %v refs %v", m.Checks, m.References)
	}
}

// Only a seal asks what is stored, for its own run, and only of object IDs.
func TestOnlyASealAsksWhatIsStored(t *testing.T) {
	s := newObjectSetSeal(t)
	manyObjects(t, s, 1)
	if _, err := s.seal(t); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, s.p, "web-app-worker", "/v1/stored", broker.Stored{DataSet: "orders", Run: "20261127t120000z", IDs: []string{strings.Repeat("a", 32)}}); code != http.StatusForbidden {
		t.Fatalf("another account asked: %d", code)
	}
	if code, body := call(t, s.p, "web-app-seal", "/v1/stored", broker.Stored{DataSet: "orders", Run: "20261127t120000z", IDs: []string{"../x"}}); code != http.StatusBadRequest {
		t.Fatalf("a name that is no object ID: %d %s", code, body)
	}
}
