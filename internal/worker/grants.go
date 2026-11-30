package worker

import (
	"context"
	"errors"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// partGrants holds the read grants the broker issues for a fetched point's stored objects, a batch at a time: a part
// without a grant still valid for a minute brings the grants of its object and the objects after it, up to
// broker.MaxObjects parts, in one call. A reader of every object of a set (a drill) so asks the broker once per batch,
// not once per object, and each call costs the broker a check of the open Restore and a read of the point's manifest.
type partGrants struct {
	job     *Job
	point   string
	objects []repository.BucketObject
	mu      sync.Mutex
	at      map[string]int // each object's position by ID
	grants  map[string]store.Grant
	id      *age.X25519Identity
}

// newPartGrants is the read grants of a point's objects, in the order they are read.
func (j *Job) newPartGrants(point string, objects []repository.BucketObject) *partGrants {
	at := make(map[string]int, len(objects))
	for i, o := range objects {
		if _, seen := at[o.ID]; !seen {
			at[o.ID] = i
		}
	}
	return &partGrants{job: j, point: point, objects: objects, at: at, grants: map[string]store.Grant{}}
}

// grant is the grant of part n of object o and the identity that opens it.
func (g *partGrants) grant(ctx context.Context, o repository.BucketObject, n int) (store.Grant, *age.X25519Identity, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	name := o.Parts[n].Name
	if gr, ok := g.grants[name]; ok && gr.Expires.After(g.job.Now().Add(time.Minute)) {
		return gr, g.id, nil
	}
	// the object's remaining parts, then the objects after it, as many parts as one batch takes
	batch := []repository.BucketObject{{Parts: o.Parts[n:]}}
	parts := len(o.Parts) - n
	if i, ok := g.at[o.ID]; ok {
		for _, next := range g.objects[i+1:] {
			if parts+len(next.Parts) > broker.MaxObjects {
				break
			}
			batch, parts = append(batch, next), parts+len(next.Parts)
		}
	}
	grants, id, err := g.job.objectGrants(ctx, g.point, batch)
	if err != nil {
		return store.Grant{}, nil, err
	}
	for k, v := range grants {
		g.grants[k] = v
	}
	g.id = id
	gr, ok := g.grants[name]
	if !ok {
		return store.Grant{}, nil, errors.New("the broker granted no read of a stored part")
	}
	return gr, g.id, nil
}
