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
// repository that holds it, and each referenced object's part count by its ID.
type pointRefs struct {
	dataSet repository.DataSet
	repo    api.ImportRepository
	counts  map[string]int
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
