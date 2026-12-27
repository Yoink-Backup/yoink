package repository_test

import (
	"math"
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

// A copy's size is its own objects and every object it references, each once, shared ones in full.
func TestACopysStoredSizeCountsEveryReferencedObjectOnce(t *testing.T) {
	m, dir := point("20261128t040000z", "base", "delta-2", "delta-2")
	x := repository.NewSizeIndex(
		listing(map[string]int64{
			dir + "data/00000.age": 200, dir + "manifest.json": 20,
			"steel/shop/orders/records/drill/2026/11/28/20261128t050000z.json": 7, // no run's object
		}),
		repository.Sizes{
			"steel/shop/orders/objects/base/00000.age": 1000, "steel/shop/orders/objects/base/00001.age": 500, "steel/shop/orders/objects/base/record.age": 3,
			"steel/shop/orders/objects/delta-2/00000.age": 60,
			"steel/shop/other/objects/base/00000.age":     9999, // another data set's object of the same ID
		})
	got, ok := x.Copy(m, dir)
	if want := (repository.CopySize{Own: 220, Referenced: 1563}); !ok || got != want || got.Stored() != 1783 {
		t.Fatalf("%+v %v, want %+v", got, ok, want)
	}
}

// Without the site's objects repository's listing a point that references objects has no size there: reporting only
// its own parts would make it look small. A point without references needs no objects repository.
func TestACopyWithReferencesHasNoSizeWithoutTheObjectsListing(t *testing.T) {
	with, withDir := point("20261127t040000z", "base")
	without, withoutDir := point("20261128t040000z")
	x := repository.NewSizeIndex(listing(map[string]int64{withDir + "manifest.json": 10, withoutDir + "manifest.json": 20}), nil)
	if got, ok := x.Copy(with, withDir); ok {
		t.Fatalf("a size without the objects: %+v", got)
	}
	if got, ok := x.Copy(without, withoutDir); !ok || got.Stored() != 20 {
		t.Fatalf("%+v %v", got, ok)
	}
}

// The logical size is what the point captured: the payload's plaintext and the data the payload only names.
func TestAPointsLogicalBytesAreItsPayloadAndTheDataItNames(t *testing.T) {
	m := &repository.Manifest{Payload: repository.Payload{Size: 4096}, Checks: map[string]string{"chunkBytes": "2000000000", "storedBytes": "7"}}
	if got := m.LogicalBytes(); got != 2000004096 {
		t.Fatal(got)
	}
	plain := &repository.Manifest{Payload: repository.Payload{Size: 123}, Checks: map[string]string{"chunkBytes": "-4"}}
	if got := plain.LogicalBytes(); got != 123 {
		t.Fatal(got)
	}
}

func TestLogicalByteChecksUseTheFullCounterRange(t *testing.T) {
	for _, tc := range []struct {
		check   string
		payload int64
		want    int64
	}{
		{"9000000000000000000", 1, 9000000000000000001},
		{"9223372036854775807", 1, math.MaxInt64},
		{"10", math.MaxInt64 - 1, math.MaxInt64},
		{"9223372036854775808", 1, 1},
		{"+10", 1, 1},
		{"00010", 1, 11},
	} {
		m := repository.Manifest{Payload: repository.Payload{Size: tc.payload}, Checks: map[string]string{"chunkBytes": tc.check}}
		if got := m.LogicalBytes(); got != tc.want {
			t.Errorf("payload %d, check %q: got %d, want %d", tc.payload, tc.check, got, tc.want)
		}
	}
}

func TestCopyByteTotalsSaturateAcrossPartsAndReferences(t *testing.T) {
	m, dir := point("20261127t040000z", "base", "delta")
	objects := orders.Prefix() + "objects/"
	x := repository.NewSizeIndex(listing(map[string]int64{dir + "a": math.MaxInt64, dir + "b": 1}),
		repository.Sizes{objects + "base/a": math.MaxInt64, objects + "base/b": 1, objects + "delta/a": 1})
	got, ok := x.Copy(m, dir)
	if !ok || got.Own != math.MaxInt64 || got.Referenced != math.MaxInt64 || got.Stored() != math.MaxInt64 {
		t.Errorf("copy %+v (known %v), stored %d", got, ok, got.Stored())
	}
}
