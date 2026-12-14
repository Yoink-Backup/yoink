package worker

import (
	"context"
	"errors"
	"maps"
	"sync"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// partGrants holds the read grants the broker issues for a fetched point's stored objects, a batch at a time: a part
// without a grant still valid for grantMargin brings the grants of its object and the objects after it, up to
// broker.MaxObjects parts, in one call. A grant goes once its part was read, or once it expired. A reader of every
// object of a set (a restore test) so asks the broker once per batch, not once per object, and each call costs the
// broker a check of the open Restore and a read of the point's manifest.
type partGrants struct {
	job     *Job
	point   string
	objects []repository.StoredObject
	mu      sync.Mutex
	at      map[string]int // each object's position by ID
	grants  map[string]store.Grant
	id      *age.X25519Identity
}

// newPartGrants is the read grants of a point's objects, in the order they are read.
func (j *Job) newPartGrants(point string, objects []repository.StoredObject) *partGrants {
	at := make(map[string]int, len(objects))
	for i, o := range objects {
		if _, seen := at[o.ID]; !seen {
			at[o.ID] = i
		}
	}
	return &partGrants{job: j, point: point, objects: objects, at: at, grants: map[string]store.Grant{}}
}

// grant is the grant of part n of object o and the identity that opens it.
func (g *partGrants) grant(ctx context.Context, o repository.StoredObject, n int) (store.Grant, *age.X25519Identity, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	name := o.Parts[n].Name
	// a grant is taken by the one read it was fetched for: the reads of a restore go through each part once, and a
	// part read again asks for a grant again, so the grants held are those of the parts ahead, not of every part read
	if gr, ok := g.grants[name]; ok && valid(gr, g.job.Now()) {
		delete(g.grants, name)
		return gr, g.id, nil
	}
	req := broker.Objects{DataSet: g.job.DataSet, Point: g.point, Objects: g.batch(o, n)}
	var answer broker.ObjectsAnswer
	if err := g.job.Broker.Post(ctx, "/v1/objects", req, &answer, answerLimit); err != nil {
		return store.Grant{}, nil, err
	}
	gr, ok := answer.Grants[name]
	if !ok {
		return store.Grant{}, nil, errors.New("the broker granted no read of a stored part")
	}
	id, err := repository.ReadIdentity(answer.Identity)
	if err != nil {
		return store.Grant{}, nil, err
	}
	// the grants of parts ahead that were never read, such as those of a stream that ended early, go once expired
	now := g.job.Now()
	maps.DeleteFunc(g.grants, func(_ string, gr store.Grant) bool { return !valid(gr, now) })
	maps.Copy(g.grants, answer.Grants)
	delete(g.grants, name)
	g.id = id
	return gr, id, nil
}

// batch takes at most one broker request's worth of parts, starting at n.
// A batch may end partway through either this object or a following object.
func (g *partGrants) batch(o repository.StoredObject, n int) []broker.ObjectRef {
	var refs []broker.ObjectRef
	appendParts := func(parts []repository.ObjectPart) {
		for _, p := range parts[:min(len(parts), broker.MaxObjects-len(refs))] {
			refs = append(refs, broker.ObjectRef{Name: p.Name, VersionID: p.VersionID})
		}
	}
	appendParts(o.Parts[n:])
	if i, ok := g.at[o.ID]; ok {
		for _, next := range g.objects[i+1:] {
			if len(refs) == broker.MaxObjects {
				break
			}
			appendParts(next.Parts)
		}
	}
	return refs
}
