package archive_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// synthetic is a repository whose listings and manifests are made up as they are read, so that what the heap holds is
// what its reader keeps of them. Every data set has the same points, each referencing all of the data set's objects.
type synthetic struct {
	store.Store
	dataSets, points, objects int

	mu         sync.Mutex
	base, peak uint64
	reads      atomic.Int64
	quiet      bool // no sampling: the test watches the heap itself
}

const syntheticPoints, syntheticObjects = "points", "objects"

type syntheticBucket struct {
	*synthetic
	bucket string
}

func (s *synthetic) open(_, bucket string) (store.Store, error) {
	return syntheticBucket{s, bucket}, nil
}

// sample takes the live heap above where it started.
func (s *synthetic) sample() {
	if s.quiet {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	if m.HeapAlloc > s.base {
		s.peak = max(s.peak, m.HeapAlloc-s.base)
	}
}

// sometimes samples at every seventh read: what a reader keeps of them accumulates, and each sample collects.
func (s *synthetic) sometimes() {
	if s.reads.Add(1)%7 == 0 {
		s.sample()
	}
}

func syntheticRun(n int) string { return fmt.Sprintf("202611%02dt040000z", n+1) }

func (s syntheticBucket) Walk(_ context.Context, prefix string, each func(store.Object) error) error {
	listed := 0
	yield := func(key string, size int64) error {
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		if listed++; listed%20000 == 0 {
			s.sample()
		}
		return each(store.Object{Key: key, Size: size, ETag: `"0123456789abcdef0123456789abcdef"`, MD5: "0123456789abcdef0123456789abcdef", LastModified: time.Unix(0, 0)})
	}
	for d := range s.dataSets {
		place := fmt.Sprintf("lab/shop/ds%05d/", d)
		if !strings.HasPrefix(place, prefix) && !strings.HasPrefix(prefix, place) {
			continue
		}
		if s.bucket == syntheticObjects {
			for o := range s.objects {
				if err := yield(fmt.Sprintf("%sobjects/%032x/00000.age", place, o), 100); err != nil {
					return err
				}
			}
			continue
		}
		for n := range s.points {
			run := syntheticRun(n)
			dir := fmt.Sprintf("%sbackups/2026/11/%02d/%s/", place, n+1, run)
			if err := yield(dir+repository.PartName(0), 10); err != nil {
				return err
			}
			if err := yield(dir+repository.ManifestName, int64(1000+40*s.objects)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s syntheticBucket) List(ctx context.Context, prefix string) ([]store.Object, error) {
	var out []store.Object
	err := s.Walk(ctx, prefix, func(o store.Object) error {
		out = append(out, o)
		return nil
	})
	s.sample()
	return out, err
}

func (s syntheticBucket) Get(_ context.Context, key, _, _ string, _ int64) ([]byte, error) {
	seg := strings.Split(key, "/")
	references := make([]string, s.objects)
	counts := make([]int, s.objects)
	for i := range references {
		references[i], counts[i] = fmt.Sprintf("%032x", i), 1
	}
	started, err := repository.RunTime(seg[7])
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(repository.Manifest{
		Format: repository.Format, Kind: "bucket", DataSet: repository.DataSet{Cluster: seg[0], Namespace: seg[1], Name: seg[2]},
		Run: seg[7], Tier: "T1", Started: started, Finished: started.Add(time.Minute), Recipients: []string{"age1lab"},
		Payload:    repository.Payload{Format: repository.PointArchive, Size: 10, SHA256: base64.StdEncoding.EncodeToString(make([]byte, 32)), Parts: []repository.Part{{Name: repository.PartName(0), Size: 10, SHA256: store.Checksum(nil)}}},
		References: references, ReferencePartCounts: counts,
	})
	s.sometimes()
	return raw, err
}

func (s syntheticBucket) Head(context.Context, string, string) (store.Info, error) {
	s.sometimes()
	return store.Info{}, nil
}

// listSynthetic lists every point of the synthetic repository and returns them with the most the live heap grew.
func listSynthetic(tb testing.TB, s *synthetic) ([]archive.RecoveryPoint, uint64) {
	tb.Helper()
	points := &archive.Points{
		Cluster: "lab", Repositories: []archive.Repository{{Site: "a", Bucket: syntheticPoints, Objects: syntheticObjects}},
		Open: s.open, DataSets: archivetestDataSets{},
	}
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	s.base, s.peak = m.HeapAlloc, 0
	list, err := listWhenRead(context.Background(), points)
	if err != nil {
		tb.Fatal(err)
	}
	s.sample()
	return list, s.peak
}

// listWhenRead lists every namespace's points, asking again as a client does while they are still being read, which a
// slow machine can make them be.
func listWhenRead(ctx context.Context, points *archive.Points) ([]archive.RecoveryPoint, error) {
	for {
		list, err := points.List(ctx, "")
		if !errors.Is(err, archive.ErrStillReading) {
			return list, err
		}
	}
}

type archivetestDataSets struct{}

func (archivetestDataSets) DataSet(context.Context, string, string) (string, bool, error) {
	return "uid", true, nil
}

// What a list holds grows with the points it returns, not with the objects its repositories hold: 200,000 stored
// objects of 50 data sets, and 150 points, stay under 32 MiB of live heap.
func TestAListsHeapDoesNotGrowWithTheRepositoriesObjects(t *testing.T) {
	const bound = 32 << 20
	s := &synthetic{dataSets: 50, points: 3, objects: 4000}
	list, peak := listSynthetic(t, s)
	if len(list) != 150 {
		t.Fatalf("%d points", len(list))
	}
	size := list[0].Spec.Copies[0].Size
	if list[0].Spec.Copies[0].State != repository.CopyVisible || size == nil || size.ReferencedBytes != 400000 || size.UniqueBytes == nil {
		t.Fatalf("a copy's state and size: %+v %+v", list[0].Spec.Copies[0], size)
	}
	t.Logf("peak live heap %.1f MiB", float64(peak)/(1<<20))
	if peak > bound {
		t.Errorf("the list held %.1f MiB, more than %d MiB", float64(peak)/(1<<20), bound>>20)
	}
}

func BenchmarkPointsList(b *testing.B) {
	for _, c := range []struct{ dataSets, points, objects int }{
		{10, 3, 4000}, {50, 3, 4000}, {200, 3, 4000}, {50, 24, 4000}, {1, 24, 200000},
	} {
		b.Run(fmt.Sprintf("dataSets=%d/points=%d/objects=%d", c.dataSets, c.dataSets*c.points, c.dataSets*c.objects), func(b *testing.B) {
			var peak uint64
			for b.Loop() {
				_, p := listSynthetic(b, &synthetic{dataSets: c.dataSets, points: c.points, objects: c.objects})
				peak = max(peak, p)
			}
			b.ReportMetric(float64(peak)/(1<<20), "peak-MiB")
		})
	}
}

// madeAhead answers a manifest's Get with a copy of one made before, so that the heap holds no more of the making than
// a driver's buffer.
type madeAhead struct {
	syntheticBucket
	manifest []byte
}

func (s madeAhead) Get(_ context.Context, key, _, _ string, _ int64) ([]byte, error) {
	return bytes.Replace(s.manifest, []byte(syntheticRun(0)), []byte(strings.Split(key, "/")[7]), 1), nil
}

func (s madeAhead) Head(context.Context, string, string) (store.Info, error) {
	return store.Info{}, nil
}

// A large data set costs its stored objects a few tens of bytes each and one manifest at a time, decoding included:
// 70,000 objects, 3 points of 40,000 references and two sites stay under 14 MiB. The heap is watched as it is, with a
// collection at every tenth of growth, so that what decoding a manifest holds for a moment counts too.
func TestALargeDataSetsListHoldsOneCompactIndexAndManifest(t *testing.T) {
	const bound = 14 << 20
	defer debug.SetGCPercent(debug.SetGCPercent(10))
	s := &synthetic{dataSets: 1, points: 3, objects: 70000, quiet: true}
	manifest, err := syntheticBucket{&synthetic{objects: 40000, quiet: true}, syntheticPoints}.Get(t.Context(), "lab/shop/ds00000/backups/2026/11/01/"+syntheticRun(0)+"/"+repository.ManifestName, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	points := &archive.Points{Cluster: "lab", DataSets: archivetestDataSets{},
		Repositories: []archive.Repository{{Site: "a", Bucket: syntheticPoints, Objects: syntheticObjects}, {Site: "b", Bucket: syntheticPoints, Objects: syntheticObjects}},
		Open: func(_, bucket string) (store.Store, error) {
			return madeAhead{syntheticBucket{s, bucket}, manifest}, nil
		}}
	runtime.GC()
	heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(heap)
	base, peak := heap[0].Value.Uint64(), uint64(0)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			metrics.Read(heap)
			if now := heap[0].Value.Uint64(); now > base {
				peak = max(peak, now-base)
			}
			select {
			case <-done:
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
	}()
	list, err := listWhenRead(t.Context(), points)
	close(done)
	<-stopped
	if err != nil || len(list) != 3 {
		t.Fatalf("%d points, %v", len(list), err)
	}
	if size := list[0].Spec.Copies[1].Size; list[0].Spec.Copies[1].State != repository.CopyVisible || size == nil || size.ReferencedBytes != 4000000 {
		t.Fatalf("a copy's state and size: %+v %+v", list[0].Spec.Copies[1], size)
	}
	t.Logf("peak heap %.1f MiB, manifest %.1f MiB", float64(peak)/(1<<20), float64(len(manifest))/(1<<20))
	if peak > bound {
		t.Errorf("the list held %.1f MiB, more than %d MiB", float64(peak)/(1<<20), bound>>20)
	}
}
