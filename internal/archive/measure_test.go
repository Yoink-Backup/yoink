package archive

import (
	"fmt"
	"math"
	"slices"
	"testing"
)

// The index of a data set's stored objects answers as its listing would: which parts are there, beyond the 64 it keeps
// in a word too, what each point references, each object once, and what no other point shares.
func TestTheStoredObjectsIndexAnswersAsTheListingDoes(t *testing.T) {
	id := func(n int) string { return fmt.Sprintf("%032x", n) }
	s := &storedObjects{index: map[objectID]int{}, more: map[partOf]bool{}}
	for key, size := range map[string]int64{
		id(1) + "/00000.age": 1000, id(1) + "/00001.age": 500, id(1) + "/record.age": 3, id(1) + "/00064.age": 2,
		id(2) + "/00000.age": 40, id(3) + "/00000.age": 60, id(4) + "/00000.age": math.MaxInt64, id(4) + "/00001.age": 1,
		"notanid/00000.age": 9999, id(5): 9999,
	} {
		s.add(key, size)
	}
	for _, c := range []struct {
		id   string
		n    int
		want bool
	}{{id(1), 0, true}, {id(1), 1, true}, {id(1), 2, false}, {id(1), 64, true}, {id(1), 65, false}, {id(2), 64, false}, {id(5), 0, false}, {"notanid", 0, false}} {
		if got := s.has(c.id, c.n); got != c.want {
			t.Errorf("part %d of %s: %v", c.n, c.id, got)
		}
	}
	var referenced []int64
	for _, references := range [][]string{{id(1), id(2), id(2)}, {id(1), id(3), id(5), "notanid"}, {id(4), id(3)}} {
		_, bytes := s.count(references)
		referenced = append(referenced, bytes)
	}
	if want := []int64{1545, 1565, math.MaxInt64}; !slices.Equal(referenced, want) {
		t.Errorf("referenced %v, want %v", referenced, want)
	}
	if got, want := s.exclusive(), []int64{40, 0, math.MaxInt64}; !slices.Equal(got, want) {
		t.Errorf("exclusive %v, want %v", got, want)
	}
}
