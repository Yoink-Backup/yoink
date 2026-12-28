package archive

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// The index of a data set's stored objects answers as its listing would: which parts are there, beyond the 64 it keeps
// in a word too, what each point references, each object once, and what no other point shares.
func TestTheStoredObjectsIndexAnswersAsTheListingDoes(t *testing.T) {
	id := func(n int) string { return fmt.Sprintf("%032x", n) }
	s := &storedObjects{}
	ref := func(id string) repository.Reference {
		parsed, ok := repository.ParseObjectID(id)
		return repository.Reference{ID: parsed, Valid: ok}
	}
	for key, size := range map[string]int64{
		id(1) + "/00000.age": 1000, id(1) + "/00001.age": 500, id(1) + "/record.age": 3, id(1) + "/00064.age": 2,
		id(2) + "/00000.age": 40, id(3) + "/00000.age": 60, id(4) + "/00000.age": math.MaxInt64, id(4) + "/00001.age": 1,
		"notanid/00000.age": 9999, id(5): 9999,
	} {
		s.add(key, size) // in the map's order, which is none
	}
	s.seal()
	for _, c := range []struct {
		id   string
		n    int
		want bool
	}{{id(1), 0, true}, {id(1), 1, true}, {id(1), 2, false}, {id(1), 64, true}, {id(1), 65, false}, {id(2), 64, false}, {id(5), 0, false}, {"notanid", 0, false}} {
		if got := s.has(ref(c.id), c.n); got != c.want {
			t.Errorf("part %d of %s: %v", c.n, c.id, got)
		}
	}
	var referenced []int64
	for _, references := range [][]string{{id(1), id(2), id(2)}, {id(1), id(3), id(5), "notanid"}, {id(4), id(3)}} {
		var refs []repository.Reference
		for _, r := range references {
			refs = append(refs, ref(r))
		}
		_, bytes := s.count(refs)
		referenced = append(referenced, bytes)
	}
	if want := []int64{1545, 1565, math.MaxInt64}; !slices.Equal(referenced, want) {
		t.Errorf("referenced %v, want %v", referenced, want)
	}
	if got, want := s.exclusive(), []int64{40, 0, math.MaxInt64}; !slices.Equal(got, want) {
		t.Errorf("exclusive %v, want %v", got, want)
	}
}

type listedObjects struct {
	store.Store
	objects []store.Object
}

func (l listedObjects) List(_ context.Context, prefix string) ([]store.Object, error) {
	var out []store.Object
	for _, o := range l.objects {
		if strings.HasPrefix(o.Key, prefix) {
			out = append(out, o)
		}
	}
	return out, nil
}

// An index over more objects than a block holds finds every one of them, whether it was listed in one walk or shard by
// shard, and no other.
func TestAListingShardByShardFindsWhatOneWalkDoes(t *testing.T) {
	var listing listedObjects
	var ids []repository.ObjectID
	for i := range 3 * blockObjects {
		// spread over the first digit only, so that a shard holds several blocks
		id, _ := repository.ParseObjectID(fmt.Sprintf("%x%031x", i%2, i))
		ids = append(ids, id)
	}
	slices.SortFunc(ids, repository.ObjectID.Compare)
	for _, id := range ids {
		listing.objects = append(listing.objects, store.Object{Key: fmt.Sprintf("d/objects/%x/00000.age", id), Size: 1})
	}
	for _, sharded := range []bool{false, true} {
		s, err := listObjects(t.Context(), listing, "d/objects/", sharded)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if !s.has(repository.Reference{ID: id, Valid: true}, 0) {
				t.Fatalf("sharded %v: %x is not found", sharded, id)
			}
		}
		unlisted, _ := repository.ParseObjectID(strings.Repeat("f", 32))
		if s.find(unlisted) != nil || len(s.exclusive()) != 0 {
			t.Fatalf("sharded %v: finds what was not listed", sharded)
		}
	}
}
