package reader

// What a poll keeps of a bucket's listing until it has read it: not the listing, which of an objects repository holds
// hundreds of thousands of objects, but what it needs of each.

import (
	"context"
	"encoding/binary"
	"math"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// lockCache is, of one bucket, the lock found of each object of its last listing, by the object's lockID: an object
// the listing no longer holds expired with its lock and is forgotten. An objects repository holds hundreds of thousands
// of objects, so an entry keeps a digest of the key and a kind, never the key.
type lockCache struct {
	// generation is the last listing's, whole or not: an entry is marked with the listing that saw its object last
	generation uint8
	// an entry's low byte is its kind's code, its high byte the generation that saw it
	entries map[lockID]uint16
}

func (c *lockCache) put(id lockID, code uint8) {
	c.entries[id] = uint16(c.generation)<<8 | uint16(code)
}

// see marks an entry's object as listed and returns its kind's code; false for an object whose lock is not known.
func (c *lockCache) see(id lockID) (uint8, bool) {
	v, ok := c.entries[id]
	if ok {
		c.put(id, uint8(v))
	}
	return uint8(v), ok
}

// forget drops what the current listing did not see; only a whole listing may.
func (c *lockCache) forget() {
	for id, v := range c.entries {
		if uint8(v>>8) != c.generation {
			delete(c.entries, id)
		}
	}
}

// bucketListing is what a listing of one bucket holds, as far as the poll needs it. Nothing of it is used where the
// listing failed.
type bucketListing struct {
	// objects is the listing itself, of a store of points only: its points are read from it
	objects []store.Object
	// written is, per data set, when each of its objects was written and its size
	written map[string]*writes
	wrong   map[string]int // data set|kind => listed objects whose cached lock is of that kind
	unknown keyQueue       // the objects whose lock is not cached
	// stored indexes the objects repository's listing by data set's prefix
	stored map[string]*repository.ObjectIndex
}

// list reads one target's listing: a store of points whole, every other one a page at a time. Cached locks are marked
// as their objects come, and forgotten only when the listing is whole.
func (r *Reader) list(ctx context.Context, t Target, locks *lockCache) (*bucketListing, error) {
	l := &bucketListing{written: map[string]*writes{}, wrong: map[string]int{}}
	if t.Role == Objects {
		l.stored = map[string]*repository.ObjectIndex{}
	}
	locks.generation++
	add := func(o store.Object) error {
		l.add(o, locks)
		return nil
	}
	prefix := r.Platform.Cluster + "/"
	if t.Role == Points {
		objects, err := t.Client.List(ctx, prefix)
		if err != nil {
			return nil, err
		}
		for _, o := range objects {
			l.add(o, locks)
		}
		l.objects = objects
	} else if err := store.Walk(ctx, t.Client, prefix, add); err != nil {
		return nil, err
	}
	for _, index := range l.stored {
		index.Seal()
	}
	locks.forget()
	return l, nil
}

func (l *bucketListing) add(o store.Object, locks *lockCache) {
	ds := dataSetOf(o.Key)
	if ds == "" {
		return
	}
	w := l.written[ds]
	if w == nil {
		// a copy: a part of the key would keep the whole key
		ds = strings.Clone(ds)
		w = &writes{}
		l.written[ds] = w
	}
	w.add(o.LastModified, o.Size)
	if l.stored != nil {
		l.index(o, len(ds))
	}
	if code, known := locks.see(lockOf(o.Key)); !known {
		l.unknown.add(o.Key, o.LastModified)
	} else if kind := kindOf(code); kind != "" {
		l.wrong[ds+"|"+kind]++
	}
}

// index adds an object to the index of its data set's stored objects; n is the length of the data set's namespace/name.
func (l *bucketListing) index(o store.Object, n int) {
	// <cluster>/<namespace>/<data set>/objects/<id>/<name>
	end := strings.IndexByte(o.Key, '/') + 1 + n + 1
	rest, ok := strings.CutPrefix(o.Key[end:], "objects/")
	if !ok {
		return
	}
	index := l.stored[o.Key[:end]]
	if index == nil {
		index = &repository.ObjectIndex{}
		l.stored[strings.Clone(o.Key[:end])] = index
	}
	index.Add(rest, o.Size)
}

// writes are a data set's objects' times and sizes, 16 bytes each, in blocks so that they grow without a copy.
type writes struct{ blocks [][]write }

type write struct {
	at   int64 // Unix nanoseconds; noTime for none
	size int64
}

const (
	writesBlock = 4096
	noTime      = math.MinInt64
)

func (w *writes) add(at time.Time, size int64) {
	n := len(w.blocks)
	if n == 0 || len(w.blocks[n-1]) == writesBlock {
		w.blocks = append(w.blocks, nil)
		n++
	}
	v := write{at: noTime, size: size}
	if !at.IsZero() {
		v.at = at.UnixNano()
	}
	w.blocks[n-1] = append(w.blocks[n-1], v)
}

func (w write) time() time.Time {
	if w.at == noTime {
		return time.Time{}
	}
	return time.Unix(0, w.at)
}

// keyQueue holds keys with their write times back to back, about the key's own bytes each: after a restart every
// object's lock is unknown, and the queue holds the whole listing's keys until their locks are read.
type keyQueue struct{ chunks [][]byte }

const keyChunk = 64 << 10

func (q *keyQueue) add(key string, written time.Time) {
	need := 2*binary.MaxVarintLen64 + binary.MaxVarintLen32 + len(key)
	n := len(q.chunks)
	if n == 0 || cap(q.chunks[n-1])-len(q.chunks[n-1]) < need {
		q.chunks = append(q.chunks, make([]byte, 0, max(keyChunk, need)))
		n++
	}
	c := binary.AppendVarint(q.chunks[n-1], written.Unix())
	c = binary.AppendVarint(c, int64(written.Nanosecond()))
	c = binary.AppendUvarint(c, uint64(len(key)))
	q.chunks[n-1] = append(c, key...)
}

// batches gives the queued objects n at a time, letting go of each part of the queue once given.
func (q *keyQueue) batches(n int, each func([]lockRead)) {
	batch := make([]lockRead, 0, n)
	for i, c := range q.chunks {
		for len(c) > 0 {
			seconds, a := binary.Varint(c)
			nanos, b := binary.Varint(c[a:])
			size, d := binary.Uvarint(c[a+b:])
			start := a + b + d
			key := string(c[start : start+int(size)])
			c = c[start+int(size):]
			batch = append(batch, lockRead{id: lockOf(key), key: key, dataSet: dataSetOf(key), written: time.Unix(seconds, nanos).UTC()})
			if len(batch) == n {
				each(batch)
				batch = batch[:0]
			}
		}
		q.chunks[i] = nil
	}
	if len(batch) > 0 {
		each(batch)
	}
}
