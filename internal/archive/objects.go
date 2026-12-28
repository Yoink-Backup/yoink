package archive

// The index of what an objects repository holds of one data set.

import (
	"context"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

const (
	blockObjects = 4096
	// an object ID's first hex digit divides the objects into shards, which can be listed side by side
	shards = 16
	// lists of the shards at once, each holding a page of its listing
	listers = 8
	// a manifest this large references some tens of thousands of objects: their listing is worth dividing
	shardedManifest = 1 << 20
)

// storedObjects is what an objects repository holds of one data set: 40 bytes per object, where its listing takes
// hundreds per key. The objects lie in blocks, so that the index grows without a copy of itself, sorted by ID as a
// listing is.
type storedObjects struct {
	shards  [shards]objectShard
	counted int // manifests counted
}

type objectShard struct {
	blocks [][]storedObject // each full but the last
	// starts[p] is the position of the first object whose ID's second to fourth digit is p or more: IDs are random, so
	// a find looks through only a few objects
	starts   []int32
	more     map[partOf]bool // parts beyond the first 64 of an object
	unsorted bool            // an object was added out of order: seal sorts
}

type storedObject struct {
	id     repository.ObjectID
	bytes  int64  // of its parts and record
	parts  uint64 // the listed parts among its first 64
	last   int32  // the last manifest that references it, from 1
	shared bool   // more than one does
}

type partOf struct {
	object repository.ObjectID
	part   int
}

// listObjects indexes what the objects repository holds under prefix, a data set's objects/: in one walk, or in one per
// shard, listers at once, which a large listing's many pages make much quicker.
func listObjects(ctx context.Context, client store.Store, prefix string, sharded bool) (*storedObjects, error) {
	s := &storedObjects{}
	add := func(o store.Object) error {
		s.add(strings.TrimPrefix(o.Key, prefix), o.Size)
		return nil
	}
	if !sharded {
		if err := store.Walk(ctx, client, prefix, add); err != nil {
			return nil, err
		}
		s.seal()
		return s, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var once sync.Once
	var failed error
	slots := make(chan struct{}, listers)
	for i := range shards {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			// a shard's keys reach no other shard, so the walks add side by side
			if err := store.Walk(ctx, client, prefix+strconv.FormatInt(int64(i), shards), add); err != nil {
				once.Do(func() {
					failed = err
					cancel()
				})
			}
		})
	}
	wg.Wait()
	if failed != nil {
		return nil, failed
	}
	s.seal()
	return s, nil
}

// add takes one object by its key below the data set's objects/.
func (s *storedObjects) add(key string, size int64) {
	dir, name, found := strings.Cut(key, "/")
	id, ok := repository.ParseObjectID(dir)
	if !found || !ok {
		return
	}
	shard := &s.shards[id[0]>>4]
	var o *storedObject
	if n := len(shard.blocks); n > 0 {
		block := shard.blocks[n-1]
		last := &block[len(block)-1]
		switch order := last.id.Compare(id); {
		case order == 0:
			o = last
		case order > 0:
			shard.unsorted = true
		}
	}
	if o == nil {
		n := len(shard.blocks)
		if n == 0 || len(shard.blocks[n-1]) == blockObjects {
			shard.blocks = append(shard.blocks, make([]storedObject, 0, blockObjects))
			n++
		}
		shard.blocks[n-1] = append(shard.blocks[n-1], storedObject{id: id})
		o = &shard.blocks[n-1][len(shard.blocks[n-1])-1]
	}
	o.bytes = store.AddBytes(o.bytes, size)
	number, isPart := strings.CutSuffix(name, ".age")
	if n, err := strconv.ParseUint(number, 10, 31); isPart && err == nil && len(number) == 5 {
		if n < 64 {
			o.parts |= 1 << n
		} else {
			if shard.more == nil {
				shard.more = map[partOf]bool{}
			}
			shard.more[partOf{id, int(n)}] = true
		}
	}
}

// seal ends the adding: a shard whose objects did not come in order, as the drivers' listings do, is sorted, and each
// shard learns where its IDs' ranges start.
func (s *storedObjects) seal() {
	for i := range s.shards {
		shard := &s.shards[i]
		if shard.unsorted {
			shard.sort()
		}
		if len(shard.blocks) == 0 {
			continue
		}
		shard.starts = make([]int32, ranges+1)
		n, p := int32(0), 0
		for _, block := range shard.blocks {
			for _, o := range block {
				for ; p <= idRange(o.id); p++ {
					shard.starts[p] = n
				}
				n++
			}
		}
		for ; p <= ranges; p++ {
			shard.starts[p] = n
		}
	}
}

// ranges is how many ranges of IDs a shard knows the start of: its IDs' second to fourth digit.
const ranges = 1 << 12

func idRange(id repository.ObjectID) int { return int(id[0]&0x0f)<<8 | int(id[1]) }

func (shard *objectShard) sort() {
	all := slices.Concat(shard.blocks...)
	slices.SortFunc(all, func(a, b storedObject) int { return a.id.Compare(b.id) })
	out := all[:0]
	for _, o := range all {
		if n := len(out); n > 0 && out[n-1].id == o.id {
			out[n-1].bytes = store.AddBytes(out[n-1].bytes, o.bytes)
			out[n-1].parts |= o.parts
			continue
		}
		out = append(out, o)
	}
	shard.blocks, shard.unsorted = slices.Collect(slices.Chunk(out, blockObjects)), false
}

// find is the object of that ID, nil when none is listed.
func (s *storedObjects) find(id repository.ObjectID) *storedObject {
	shard := &s.shards[id[0]>>4]
	if shard.starts == nil {
		return nil
	}
	low, high := int(shard.starts[idRange(id)]), int(shard.starts[idRange(id)+1])
	for low < high {
		middle := int(uint(low+high) >> 1)
		o := &shard.blocks[middle/blockObjects][middle%blockObjects]
		switch order := o.id.Compare(id); {
		case order < 0:
			low = middle + 1
		case order > 0:
			high = middle
		default:
			return o
		}
	}
	return nil
}

// has says whether part n of the referenced object is listed.
func (s *storedObjects) has(r repository.Reference, n int) bool {
	if !r.Valid {
		return false
	}
	if n >= 64 {
		return s.shards[r.ID[0]>>4].more[partOf{r.ID, n}]
	}
	o := s.find(r.ID)
	return o != nil && o.parts&(1<<n) != 0
}

// count adds a manifest's references and returns its ordinal and the bytes of the objects it references, each once.
func (s *storedObjects) count(references []repository.Reference) (ordinal int, bytes int64) {
	ordinal = s.counted
	s.counted++
	mark := int32(ordinal + 1)
	for _, r := range references {
		if !r.Valid {
			continue
		}
		o := s.find(r.ID)
		if o == nil || o.last == mark {
			continue
		}
		o.shared = o.shared || o.last != 0
		o.last = mark
		bytes = store.AddBytes(bytes, o.bytes)
	}
	return ordinal, bytes
}

// exclusive are, by manifest's ordinal, the bytes of the objects that only it references.
func (s *storedObjects) exclusive() []int64 {
	out := make([]int64, s.counted)
	for _, shard := range s.shards {
		for _, block := range shard.blocks {
			for _, o := range block {
				if o.last != 0 && !o.shared {
					out[o.last-1] = store.AddBytes(out[o.last-1], o.bytes)
				}
			}
		}
	}
	return out
}

// references are a manifest's references against the index, as repository.CopyStateOf asks about them.
type references struct {
	refs   []repository.Reference
	stored *storedObjects
}

func (r references) Len() int             { return len(r.refs) }
func (r references) Stored(i, n int) bool { return r.stored.has(r.refs[i], n) }

// ID is the i-th reference as text; "" for one of another shape, which no manifest records a part count for.
func (r references) ID(i int) string {
	if !r.refs[i].Valid {
		return ""
	}
	return hex.EncodeToString(r.refs[i].ID[:])
}
