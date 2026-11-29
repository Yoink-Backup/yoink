package copier

import (
	"slices"
	"testing"
	"time"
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
