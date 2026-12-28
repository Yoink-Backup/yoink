package broker

import (
	"slices"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A restore's fetch asks /v1/objects for the grants of a point's parts in batches, thousands of times for a large
// point, and the broker admits each part only if the point's manifest references it. The manifest of such a point
// references hundreds of thousands of objects, so the broker keeps what it read of the manifests of the last few
// points it was asked about for a few minutes: their references and part counts, by the place the manifest was found
// in and the point's ID, which is the manifest's SHA-256. Every call still checks the open Restore and the import as
// before; only the search for the manifest, its read and its parse are kept.

// PointRefsFor is how long the broker keeps a point's references after their last use, and PointRefsKept how many
// points' references it keeps at most, the least recently used going first.
const (
	PointRefsFor  = 5 * time.Minute
	PointRefsKept = 4
)

// pointRefs is what /v1/objects needs of a point's manifest: the data set and, for an import's point, the import's
// repository that holds it, and each referenced object's part count.
type pointRefs struct {
	dataSet repository.DataSet
	repo    api.ImportRepository
	counts  objectCounts
}

// objectCounts holds the part count of each referenced object in 20 bytes, sorted by ID: a map by the IDs' text took
// three times as much.
type objectCounts []objectCount

type objectCount struct {
	id    repository.ObjectID
	parts uint32 // at most 100000 (Manifest.Validate)
}

// newObjectCounts pairs a manifest's references with their part counts, which are as many. A reference that is no
// object ID is left out: no request can name it.
func newObjectCounts(refs []repository.Reference, parts []int) objectCounts {
	out := make(objectCounts, 0, len(refs))
	for i, r := range refs {
		if r.Valid {
			out = append(out, objectCount{r.ID, uint32(parts[i])})
		}
	}
	slices.SortFunc(out, func(a, b objectCount) int { return a.id.Compare(b.id) })
	return out
}

// of answers the part count of the object named id, false if the point does not reference it.
func (c objectCounts) of(id string) (int, bool) {
	want, ok := repository.ParseObjectID(id)
	if !ok {
		return 0, false
	}
	i, ok := slices.BinarySearchFunc(c, want, func(o objectCount, id repository.ObjectID) int { return o.id.Compare(id) })
	if !ok {
		return 0, false
	}
	return int(c[i].parts), true
}

// pointRefsCache keeps the references of the points used last, each until PointRefsFor after its last use.
type pointRefsCache struct {
	mu      sync.Mutex
	entries []pointRefsEntry // the least recently used first
}

type pointRefsEntry struct {
	key   string
	refs  *pointRefs
	until time.Time
}

// get answers the references kept under key, nil if none are kept or they expired.
func (c *pointRefsCache) get(key string, now time.Time) *pointRefs {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(e pointRefsEntry) bool { return !now.Before(e.until) })
	i := slices.IndexFunc(c.entries, func(e pointRefsEntry) bool { return e.key == key })
	if i < 0 {
		return nil
	}
	e := c.entries[i]
	e.until = now.Add(PointRefsFor)
	c.entries = append(slices.Delete(c.entries, i, i+1), e)
	return e.refs
}

// put keeps refs under key, and lets go of the least recently used beyond PointRefsKept.
func (c *pointRefsCache) put(key string, refs *pointRefs, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = slices.DeleteFunc(c.entries, func(e pointRefsEntry) bool { return e.key == key || !now.Before(e.until) })
	c.entries = append(c.entries, pointRefsEntry{key: key, refs: refs, until: now.Add(PointRefsFor)})
	if extra := len(c.entries) - PointRefsKept; extra > 0 {
		c.entries = slices.Delete(c.entries, 0, extra)
	}
}
