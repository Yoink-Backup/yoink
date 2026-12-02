package copier

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A listing finds the keys below a prefix in its sorted index, the copier's own writes since included.
func TestBelowFindsTheListedAndTheWrittenKeys(t *testing.T) {
	l := &listing{objects: map[string]time.Time{"a/objects/x/0": {}, "a/objects/y/0": {}, "a/objects/x/1": {}, "b/0": {}}}
	if got := l.below("a/objects/x/"); !slices.Equal(got, []string{"a/objects/x/0", "a/objects/x/1"}) {
		t.Fatal(got)
	}
	l.add("a/objects/x/2", time.Now())
	l.add("a/objects/w/0", time.Now())
	if got := l.below("a/objects/x/"); !slices.Equal(got, []string{"a/objects/x/0", "a/objects/x/1", "a/objects/x/2"}) {
		t.Fatal(got)
	}
	if got := l.below("c/"); len(got) != 0 {
		t.Fatal(got)
	}
}

func BenchmarkLegacyReferenceLookup(b *testing.B) {
	ds := repository.DataSet{Cluster: "lab", Namespace: "app", Name: "archive"}
	id := repository.NewObjectID()
	key, err := ds.ObjectKey("20261124t040000z", repository.ManifestName)
	if err != nil {
		b.Fatal(err)
	}
	l := &listing{
		objects: map[string]time.Time{key: {}},
		manifests: map[string]*repository.Manifest{
			key: {DataSet: ds, References: []string{id}, ReferencePartCounts: []int{2}},
		},
	}
	for i := range 100_000 {
		l.objects[fmt.Sprintf("lab/app/other-%d/backups/2026/11/24/run/data/%05d.age", i/100, i%100)] = time.Time{}
	}
	// The copy of the point's payload has already indexed this listing.
	l.below(ds.Prefix())
	for b.Loop() {
		counts, err := l.referenceCounts(b.Context(), ds)
		if err != nil || counts[id] != 2 {
			b.Fatalf("counts %v, error %v", counts, err)
		}
	}
}
