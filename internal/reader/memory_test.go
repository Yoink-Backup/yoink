package reader_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// memObject is one object of a memStore.
type memObject struct {
	body []byte
	size int64
	at   time.Time
}

// memStore is a repository in memory that answers a listing, a lock and a manifest at once, so that a test can give
// the reader as many objects as a large data set's repository holds; every object carries its repository's lock.
type memStore struct {
	store.Store
	days    int
	mu      sync.Mutex
	objects map[string]memObject
	lists   int
}

func (m *memStore) put(key string, o memObject) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = o
}

func (m *memStore) List(_ context.Context, prefix string) ([]store.Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lists++
	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]store.Object, 0, len(keys))
	for _, k := range keys {
		o := m.objects[k]
		// a listing's strings are its own, as a decoded response's are
		out = append(out, store.Object{Key: strings.Clone(k), Size: o.size, LastModified: o.at,
			ETag: fmt.Sprintf(`"%032x"`, len(k)), MD5: fmt.Sprintf("%032x", len(k))})
	}
	return out, nil
}

func (m *memStore) Head(_ context.Context, key, _ string) (store.Info, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o := m.objects[key]
	return store.Info{Size: o.size, LastModified: o.at, Lock: store.Lock{Mode: store.Compliance, Until: o.at.AddDate(0, 0, m.days)}}, nil
}

func (m *memStore) Get(_ context.Context, key, _, _ string, _ int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]byte(nil), m.objects[key].body...), nil
}

// inMemory is a reader of the two-site placement (placementtest.Pair) whose repositories are memStores, by bucket.
func inMemory(t *testing.T) (*reader.Reader, map[string]*memStore) {
	t.Helper()
	stores := map[string]*memStore{}
	locations, err := reader.Locations(placementtest.Read(t, placementtest.Pair()), func(_ string, st placement.Store) (store.Store, error) {
		days, err := strconv.Atoi(st.Bucket[strings.LastIndex(st.Bucket, "-r")+2:])
		if err != nil {
			return nil, err
		}
		s := &memStore{days: days, objects: map[string]memObject{}}
		stores[st.Bucket] = s
		return s, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return &reader.Reader{Platform: platform, Tolerance: 15 * time.Minute, Now: time.Now,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Locations: locations}, stores
}

// heap is the heap's live bytes after a collection.
func heap() int64 {
	runtime.GC()
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return int64(s.HeapAlloc)
}

// bucketPoint is a point of a bucket data set at both sites: its part in the points repository (r30) and its manifest,
// which references every one of ids, each an object of one part in the objects repository (r60).
func bucketPoint(t *testing.T, stores map[string]*memStore, run string, at time.Time, ids []string, counts bool) int64 {
	t.Helper()
	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}
	m := repository.Manifest{
		Format: 1, Kind: "bucket", DataSet: d, Run: run, Tier: "T2", IntervalSeconds: 86400, Recipients: []string{"age1x"},
		Payload:    repository.Payload{Parts: []repository.Part{{Name: "data/00000.age", Size: 3, SHA256: "x"}}},
		References: ids,
	}
	if counts {
		m.ReferencePartCounts = make([]int, len(ids))
		for i := range ids {
			m.ReferencePartCounts[i] = 1
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := d.BackupDir(run)
	if err != nil {
		t.Fatal(err)
	}
	for _, site := range []string{"a", "b"} {
		for _, id := range ids {
			stores[site+"-r60"].put(d.Prefix()+repository.ObjectPartName(id, 0), memObject{size: 1 << 20, at: at})
		}
		stores[site+"-r30"].put(dir+"data/00000.age", memObject{size: 3, at: at})
		stores[site+"-r30"].put(dir+repository.ManifestName, memObject{body: data, size: int64(len(data)), at: at.Add(time.Minute)})
	}
	return 2 * int64(len(data))
}

func objectIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = repository.NewObjectID()
	}
	return ids
}

// A poll lists each site's objects repository once, however many repositories of points reference its objects: every
// listing of it holds each of its objects, and a large data set's objects repository holds the most of any.
func TestAPollListsEachObjectsRepositoryOnce(t *testing.T) {
	r, stores := inMemory(t)
	bucketPoint(t, stores, "20261124t040000z", time.Now().UTC().Add(-time.Hour).Truncate(time.Second), objectIDs(3), true)
	for range 2 {
		for _, s := range stores {
			s.lists = 0
		}
		r.Poll(t.Context())
		for _, b := range []string{"a-r60", "b-r60"} {
			if n := stores[b].lists; n != 1 {
				t.Errorf("%s listed %d times in one poll", b, n)
			}
		}
	}
	if f := r.Findings().DataSets["web-app/web-app-postgresql"]["region-a"]; f.LatestPoint == nil || f.LatestPoint.State != repository.CopyVisible {
		t.Fatalf("the point is not visible: %+v", f)
	}
}

// What the reader keeps between polls of every object it checked the lock of is a few dozen bytes: the objects
// repository of a large data set holds hundreds of thousands of objects in each region, and the reader runs with a
// fixed memory limit.
func TestTheReaderKeepsLittleOfEachObjectBetweenPolls(t *testing.T) {
	const n = 20000
	r, stores := inMemory(t)
	bucketPoint(t, stores, "20261124t040000z", time.Now().UTC().Add(-time.Hour).Truncate(time.Second), objectIDs(n), true)
	before := heap()
	r.Poll(t.Context())
	kept := heap() - before
	runtime.KeepAlive(r)
	runtime.KeepAlive(stores)
	if f := r.Findings().DataSets["web-app/web-app-postgresql"]["region-a"]; f.LatestPoint == nil || f.LatestPoint.State != repository.CopyVisible {
		t.Fatalf("the point is not visible: %+v", f)
	}
	// both sites' objects, and per site the newest manifest's references (a reference's ID, 48 bytes in memory)
	if per := kept/(2*n) - 2*48/2; per > 64 {
		t.Errorf("the reader keeps %d bytes of each object between polls (%d in all)", per, kept)
	}
}

// The reader keeps the manifest of each data set's newest point it read, not every manifest it ever read: a large data
// set's manifest names every object it references, and a repository keeps a new point per run for its lock's days.
// Older manifests without part counts are read as witnesses of the newest one's, which keeps none of them either.
func TestTheReaderKeepsOnlyTheManifestsTheNextPollReads(t *testing.T) {
	for _, counts := range []bool{true, false} {
		t.Run(fmt.Sprintf("counts=%t", counts), func(t *testing.T) {
			const refs, runs = 20000, 8
			r, stores := inMemory(t)
			ids := objectIDs(refs)
			first := time.Now().UTC().Add(-time.Duration(runs+1) * 24 * time.Hour).Truncate(time.Second)
			bucketPoint(t, stores, first.Format("20060102t150405z"), first, ids, true)
			r.Poll(t.Context())
			base := heap()
			var written int64 // the new manifests the stores hold
			for i := 1; i <= runs; i++ {
				at := first.Add(time.Duration(i) * 24 * time.Hour)
				written += bucketPoint(t, stores, at.Format("20060102t150405z"), at, ids, counts)
				r.Poll(t.Context())
			}
			grown := heap() - base
			runtime.KeepAlive(r)
			runtime.KeepAlive(stores)
			f := r.Findings().DataSets["web-app/web-app-postgresql"]["region-a"]
			if want := first.Add(runs * 24 * time.Hour).Format("20060102t150405z"); f.Run != want {
				t.Fatalf("newest %q, want %q: %+v", f.Run, want, f)
			}
			// beyond the stores' new manifests, at most one more manifest's references in memory at both sites
			one := int64(refs * 48)
			if grown-written > 2*one {
				t.Errorf("the heap grew by %d bytes over %d new points (a manifest holds about %d)", grown, runs, one)
			}
		})
	}
}
