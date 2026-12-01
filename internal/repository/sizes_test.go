package repository_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func listing(sizes map[string]int64) map[string]store.Object {
	out := map[string]store.Object{}
	for k, n := range sizes {
		out[k] = store.Object{Key: k, Size: n}
	}
	return out
}

var orders = repository.DataSet{Cluster: "steel", Namespace: "shop", Name: "orders"}

func point(run string, references ...string) (*repository.Manifest, string) {
	dir, _ := orders.BackupDir(run)
	return &repository.Manifest{DataSet: orders, Run: run, References: references}, dir
}

// A point's stored size counts every object it needs, shared ones in full; its unique size only what no other point
// of the data set references. So two points that share a chunk add up to more than the site holds as stored, and to
// less as unique.
func TestACopysStoredSizeCountsSharedObjectsAndItsUniqueSizeDoesNot(t *testing.T) {
	first, firstDir := point("20261127t040000z", "base", "delta-1")
	second, secondDir := point("20261128t040000z", "base", "delta-2", "delta-2")
	x := repository.NewSizeIndex(
		listing(map[string]int64{
			firstDir + "data/00000.age": 100, firstDir + "manifest.json": 10, firstDir + "catalog.json": 5, firstDir + "evidence.json": 1,
			secondDir + "data/00000.age": 200, secondDir + "manifest.json": 20,
			"steel/shop/orders/records/drill/2026/11/28/20261128t050000z.json": 7, // no run's object
		}),
		listing(map[string]int64{
			"steel/shop/orders/objects/base/00000.age": 1000, "steel/shop/orders/objects/base/00001.age": 500, "steel/shop/orders/objects/base/record.age": 3,
			"steel/shop/orders/objects/delta-1/00000.age": 40,
			"steel/shop/orders/objects/delta-2/00000.age": 60,
			"steel/shop/other/objects/base/00000.age":     9999, // another data set's object of the same ID
		}))
	x.Count(first)
	x.Count(second)
	got, ok := x.Copy(first, firstDir)
	if want := (repository.CopySize{Own: 116, Referenced: 1543, Unique: 156, UniqueKnown: true}); !ok || got != want {
		t.Fatalf("first: %+v %v, want %+v", got, ok, want)
	}
	if got.Stored() != 1659 {
		t.Fatalf("stored %d", got.Stored())
	}
	got, ok = x.Copy(second, secondDir)
	if want := (repository.CopySize{Own: 220, Referenced: 1563, Unique: 280, UniqueKnown: true}); !ok || got != want {
		t.Fatalf("second: %+v %v, want %+v", got, ok, want)
	}
}

// Without the site's objects repository's listing a point that references objects has no size there: reporting only
// its own parts would make it look small. A point without references needs no objects repository.
func TestACopyWithReferencesHasNoSizeWithoutTheObjectsListing(t *testing.T) {
	with, withDir := point("20261127t040000z", "base")
	without, withoutDir := point("20261128t040000z")
	x := repository.NewSizeIndex(listing(map[string]int64{withDir + "manifest.json": 10, withoutDir + "manifest.json": 20}), nil)
	x.Count(with)
	x.Count(without)
	if got, ok := x.Copy(with, withDir); ok {
		t.Fatalf("a size without the objects: %+v", got)
	}
	if got, ok := x.Copy(without, withoutDir); !ok || got.Stored() != 20 || got.Unique != 20 {
		t.Fatalf("%+v %v", got, ok)
	}
}

// A point whose manifest could not be read may share any object, so no copy of its data set claims unique bytes.
func TestAnUnreadManifestLeavesTheDataSetsUniqueSizesUnknown(t *testing.T) {
	m, dir := point("20261127t040000z", "base")
	x := repository.NewSizeIndex(listing(map[string]int64{dir + "manifest.json": 10}), listing(map[string]int64{"steel/shop/orders/objects/base/00000.age": 1000}))
	x.Count(m)
	x.Uncounted(orders)
	got, ok := x.Copy(m, dir)
	if !ok || got.UniqueKnown || got.Stored() != 1010 {
		t.Fatalf("%+v %v", got, ok)
	}
}

// The logical size is what the point captured: the payload's plaintext and the data the payload only names.
func TestAPointsLogicalBytesAreItsPayloadAndTheDataItNames(t *testing.T) {
	m := &repository.Manifest{Payload: repository.Payload{Size: 4096}, Checks: map[string]string{"chunkBytes": "2000000000", "objectBytes": "56445884", "storedBytes": "7"}}
	if got := m.LogicalBytes(); got != 2056449980 {
		t.Fatal(got)
	}
	plain := &repository.Manifest{Payload: repository.Payload{Size: 123}, Checks: map[string]string{"chunkBytes": "-4"}}
	if got := plain.LogicalBytes(); got != 123 {
		t.Fatal(got)
	}
}
