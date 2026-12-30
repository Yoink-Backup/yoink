package worker

import (
	"context"
	"errors"
	"maps"
	"sync"
	"sync/atomic"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// partGrants holds the read grants the broker issues for a fetched point's stored objects, a batch at a time, in the
// order a download reads them: a part without a grant still valid for grantMargin brings the grants of the parts after
// the last one asked for, up to broker.MaxObjects parts, in one call, and once fewer than half a batch of grants is
// left, one call in the background brings the next batch before the reads need it. At most one call is in flight; a
// read whose grant it brings waits for it, and gets its error. A grant goes once every read of its part the order holds
// used it, such as both reads of a deduplicated chunk's object that two files share, or once it expired: a grant is a
// presigned request, good for any number of reads until it expires, and goes after use only so that a restore holds
// the grants of the parts ahead, not of every part it read (#571). A download so asks the broker once per batch, not
// once per object, and its reads do not wait for the broker beyond the first batch while the broker answers faster
// than the store serves a batch.
type partGrants struct {
	// ctx bounds the broker calls: the fetch's or the download's, which outlasts each read that starts a call
	ctx     context.Context
	job     *Job
	point   string
	objects []repository.StoredObject
	at      map[string]int // each object's first position by ID
	// repeats holds, of each part the order reads more than once, how many reads of it come after its first; reads
	// holds, of such a part whose grant is held, the reads that grant still serves beyond the next
	repeats map[string]int
	reads   map[string]int
	// waits, when set, counts the reads that waited for a broker call
	waits *atomic.Int64

	mu     sync.Mutex
	grants map[string]store.Grant
	id     *age.X25519Identity
	// next is the first part no call asked for yet: object next.object's part next.part
	next partAt
	// call is the broker call in flight, nil while none is
	call *grantCall
}

// partAt is part part of the object at position object of a partGrants' objects.
type partAt struct{ object, part int }

func (a partAt) before(b partAt) bool {
	return a.object < b.object || (a.object == b.object && a.part < b.part)
}

// grantCall is one broker call for a batch of grants: done closes once err is set and its grants are held.
type grantCall struct {
	names map[string]bool
	done  chan struct{}
	err   error
}

// newPartGrants is the read grants of a point's objects, in the order they are read, whose broker calls end with ctx.
func (j *Job) newPartGrants(ctx context.Context, point string, objects []repository.StoredObject) *partGrants {
	at := make(map[string]int, len(objects))
	repeats := map[string]int{}
	for i, o := range objects {
		if _, seen := at[o.ID]; !seen {
			at[o.ID] = i
			continue
		}
		for _, p := range o.Parts {
			repeats[p.Name]++
		}
	}
	return &partGrants{
		ctx: ctx, job: j, point: point, objects: objects, at: at, repeats: repeats, grants: map[string]store.Grant{},
	}
}

// grant is the grant of part n of object o and the identity that opens it.
func (g *partGrants) grant(ctx context.Context, o repository.StoredObject, n int) (store.Grant, *age.X25519Identity, error) {
	name := o.Parts[n].Name
	waited := false
	g.mu.Lock()
	for {
		// a grant serves the reads of its part the order holds, then goes: the grants held are those of the parts ahead,
		// not of every part read, and a part read more often than the order holds asks for a grant again
		if gr, ok := g.grants[name]; ok && valid(gr, g.job.Now()) {
			if g.reads[name] > 0 {
				g.reads[name]--
			} else {
				delete(g.grants, name)
				delete(g.reads, name)
			}
			id := g.id
			g.refill()
			g.mu.Unlock()
			return gr, id, nil
		}
		if !waited && g.waits != nil {
			g.waits.Add(1)
		}
		waited = true
		c := g.call
		if c == nil {
			c = g.start(o, n)
		}
		g.mu.Unlock()
		select {
		case <-c.done:
		case <-ctx.Done():
			return store.Grant{}, nil, ctx.Err()
		}
		g.mu.Lock()
		if !c.names[name] {
			continue // the call brought other parts' grants: this part's comes with a call of its own
		}
		if c.err != nil {
			g.mu.Unlock()
			return store.Grant{}, nil, c.err
		}
		if gr, ok := g.grants[name]; !ok || !valid(gr, g.job.Now()) {
			g.mu.Unlock()
			return store.Grant{}, nil, errors.New("the broker granted no read of a stored part")
		}
	}
}

// start starts the call that brings part n of object o's grant, under mu: the batch from the first part not asked
// for yet when o's part is among the next batch's, else from o's part, such as a part read again.
func (g *partGrants) start(o repository.StoredObject, n int) *grantCall {
	if i, ok := g.at[o.ID]; ok {
		if want := (partAt{i, n}); !want.before(g.next) {
			if refs, to := g.batch(g.next); containsPart(refs, o.Parts[n].Name) {
				return g.send(refs, g.next, to)
			}
			refs, to := g.batch(want)
			return g.send(refs, want, to)
		}
	}
	var refs []broker.ObjectRef
	for _, p := range o.Parts[n:min(len(o.Parts), n+broker.MaxObjects)] {
		refs = append(refs, broker.ObjectRef{Name: p.Name, VersionID: p.VersionID})
	}
	return g.send(refs, g.next, g.next)
}

// refill starts the call of the next batch in the background, under mu, once fewer than half a batch of grants is
// held, no call is in flight and the order has parts no call asked for.
func (g *partGrants) refill() {
	if g.call != nil || len(g.grants) >= broker.MaxObjects/2 || g.next.object >= len(g.objects) {
		return
	}
	refs, to := g.batch(g.next)
	if len(refs) == 0 {
		g.next = to // the rest of the order's grants are held
		return
	}
	g.send(refs, g.next, to)
}

// send asks the broker for refs' grants in a call of its own, under mu: a batch of the order from from, at or after
// next, to to moves next to to, and back if the call fails, so the reads that need its grants ask for them again.
func (g *partGrants) send(refs []broker.ObjectRef, from, to partAt) *grantCall {
	c := &grantCall{names: make(map[string]bool, len(refs)), done: make(chan struct{})}
	for _, r := range refs {
		c.names[r.Name] = true
	}
	moves := !from.before(g.next) && g.next.before(to)
	if moves {
		g.next = to
	}
	g.call = c
	go func() {
		req := broker.Objects{DataSet: g.job.DataSet, Point: g.point, Site: g.job.Site, Objects: refs}
		var answer broker.ObjectsAnswer
		err := g.job.Broker.Post(g.ctx, "/v1/objects", req, &answer, answerLimit)
		var id *age.X25519Identity
		if err == nil {
			err = broker.AnswersFor(g.job.Site, answer.Site)
		}
		if err == nil {
			id, err = repository.ReadIdentity(answer.Identity)
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		defer close(c.done)
		g.call = nil
		c.err = err
		if err != nil {
			if moves && g.next == to {
				g.next = from
			}
			return
		}
		// the grants of parts ahead that were never read, such as those of a stream that ended early, go once expired
		now := g.job.Now()
		maps.DeleteFunc(g.grants, func(_ string, gr store.Grant) bool { return !valid(gr, now) })
		maps.DeleteFunc(g.reads, func(name string, _ int) bool { _, held := g.grants[name]; return !held })
		for name, gr := range answer.Grants {
			if c.names[name] {
				g.grants[name] = gr
				if n := g.repeats[name]; n > 0 {
					if g.reads == nil {
						g.reads = map[string]int{}
					}
					g.reads[name] = n
				}
			}
		}
		g.id = id
	}()
	return c
}

// batch takes at most one broker request's worth of parts of the order, starting at part from.part of the object at
// from.object, and answers them and the first part after them. It leaves out the parts whose grants are held and a
// part it took already, such as that of an object read twice. A batch may end partway through an object.
func (g *partGrants) batch(from partAt) ([]broker.ObjectRef, partAt) {
	var refs []broker.ObjectRef
	taken := map[string]bool{}
	now := g.job.Now()
	at := from
	for ; at.object < len(g.objects); at = (partAt{at.object + 1, 0}) {
		parts := g.objects[at.object].Parts
		for ; at.part < len(parts); at.part++ {
			if len(refs) == broker.MaxObjects {
				return refs, at
			}
			p := parts[at.part]
			if gr, held := g.grants[p.Name]; taken[p.Name] || (held && valid(gr, now)) {
				continue
			}
			taken[p.Name] = true
			refs = append(refs, broker.ObjectRef{Name: p.Name, VersionID: p.VersionID})
		}
	}
	return refs, at
}

// containsPart says whether refs name the part name.
func containsPart(refs []broker.ObjectRef, name string) bool {
	for _, r := range refs {
		if r.Name == name {
			return true
		}
	}
	return false
}
