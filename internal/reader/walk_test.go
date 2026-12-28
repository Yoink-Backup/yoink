package reader_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// paged is a memStore whose listing comes an object at a time and may break off after a number of them; it counts the
// locks read, and can end the poll's context at one of them.
type paged struct {
	*memStore
	breakAfter atomic.Int64 // objects a walk gives before it fails; 0 for all
	heads      atomic.Int64
	cancelAt   int64
	cancel     context.CancelFunc
}

func (p *paged) Walk(ctx context.Context, prefix string, each func(store.Object) error) error {
	objects, err := p.List(ctx, prefix)
	if err != nil {
		return err
	}
	for i, o := range objects {
		if n := p.breakAfter.Load(); n > 0 && int64(i) >= n {
			return errors.New("the next page did not come")
		}
		if err := each(o); err != nil {
			return err
		}
	}
	return nil
}

func (p *paged) Head(ctx context.Context, key, version string) (store.Info, error) {
	if n := p.heads.Add(1); p.cancel != nil && n >= p.cancelAt {
		p.cancel()
		return store.Info{}, context.Canceled
	}
	return p.memStore.Head(ctx, key, version)
}

// pagedObjects puts a paged store in place of each site's objects store.
func pagedObjects(r *reader.Reader, stores map[string]*memStore) map[string]*paged {
	out := map[string]*paged{}
	for i := range r.Locations {
		for j := range r.Locations[i].Targets {
			t := &r.Locations[i].Targets[j]
			if t.Role == reader.Objects {
				p := &paged{memStore: stores[t.Store.Bucket]}
				t.Client, out[t.Store.Bucket] = p, p
			}
		}
	}
	return out
}

const walked = "web-app/web-app-postgresql"

func objectsSize(r *reader.Reader) int64 {
	for _, s := range r.Findings().DataSets[walked]["region-a"].Sizes {
		if strings.HasSuffix(s.Repository, "-r60") {
			return s.StoredBytes
		}
	}
	return 0
}

// A listing that breaks off after some of its objects is no listing: nothing of it reaches the findings, the points'
// references stay unverified on the first poll, what the last whole listing showed stays afterwards, and the locks
// read before are still known.
func TestAWalkThatBreaksOffChangesNothingItSawAndForgetsNoLock(t *testing.T) {
	r, stores := inMemory(t)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	bucketPoint(t, stores, "20261124t040000z", at, objectIDs(10), true)
	objects := pagedObjects(r, stores)
	a := objects["a-r60"]

	a.breakAfter.Store(4)
	r.Poll(t.Context())
	f := r.Findings().DataSets[walked]["region-a"]
	if objectsSize(r) != 0 || f.LatestPoint == nil || f.LatestPoint.State != repository.CopyUnverified || a.heads.Load() != 0 {
		t.Fatalf("first poll: size %d, point %+v, %d locks read", objectsSize(r), f.LatestPoint, a.heads.Load())
	}

	a.breakAfter.Store(0)
	r.Poll(t.Context())
	if got := a.heads.Load(); got != 10 || objectsSize(r) != 10<<20 {
		t.Fatalf("whole listing: %d locks read, size %d", got, objectsSize(r))
	}

	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}
	a.put(d.Prefix()+repository.ObjectPartName(repository.NewObjectID(), 0), memObject{size: 1 << 20, at: at})
	a.breakAfter.Store(4)
	r.Poll(t.Context())
	if got := a.heads.Load(); got != 10 || objectsSize(r) != 10<<20 {
		t.Fatalf("broken listing: %d locks read, size %d", got, objectsSize(r))
	}

	a.breakAfter.Store(0)
	r.Poll(t.Context())
	if got := a.heads.Load(); got != 11 || objectsSize(r) != 11<<20 {
		t.Fatalf("after it: %d locks read (want the new object's only), size %d", got, objectsSize(r))
	}
}

// A poll whose context ends while it reads locks counts every lock it did not read, as unread.
func TestLocksNotReadWhenThePollEndsAreCountedUnread(t *testing.T) {
	r, stores := inMemory(t)
	bucketPoint(t, stores, "20261124t040000z", time.Now().UTC().Add(-time.Hour).Truncate(time.Second), objectIDs(100), true)
	objects := pagedObjects(r, stores)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := objects["a-r60"]
	a.cancelAt, a.cancel = 41, cancel
	r.Poll(ctx)
	// the other stores' locks may or may not have been read before the end
	if got := r.Findings().DataSets[walked]["region-a"].Unread; got < 60 {
		t.Errorf("%d locks unread, want the 60 of the objects store at least", got)
	}
}
