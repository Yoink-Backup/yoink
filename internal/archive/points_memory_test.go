package archive_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"runtime"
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
	list, err := points.List(context.Background(), "")
	if err != nil {
		tb.Fatal(err)
	}
	s.sample()
	return list, s.peak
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
