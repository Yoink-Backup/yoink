package broker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platform "github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

const (
	benchReferences = 370_000
	benchRuns       = 14
)

// benchStore is an object storage that costs the broker's side only: it serves bytes made once, listings 1000 keys a page.
type benchStore struct {
	dir  string // the objects as files, so that the fixtures take none of the heap measured
	keys []string
	size map[string]int64
}

func (s *benchStore) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if r.URL.Query().Get("list-type") == "2" {
		prefix, after := r.URL.Query().Get("prefix"), r.URL.Query().Get("continuation-token")
		var b bytes.Buffer
		b.WriteString("<ListBucketResult>")
		i, n := sort.SearchStrings(s.keys, max(prefix, after)), 0
		for ; i < len(s.keys) && strings.HasPrefix(s.keys[i], prefix) && n < 1000; i, n = i+1, n+1 {
			fmt.Fprintf(&b, "<Contents><Key>%s</Key><Size>%d</Size><ETag>\"0123456789abcdef0123456789abcdef\"</ETag><LastModified>2026-12-01T00:00:00Z</LastModified></Contents>", s.keys[i], s.size[s.keys[i]])
		}
		if i < len(s.keys) && strings.HasPrefix(s.keys[i], prefix) {
			fmt.Fprintf(&b, "<IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken>", s.keys[i])
		}
		b.WriteString("</ListBucketResult>")
		body = b.Bytes()
	} else {
		f, err := os.Open(filepath.Join(s.dir, strings.ReplaceAll(key, "/", "_")))
		if err != nil {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 200, Body: f, ContentLength: s.size[key], Header: http.Header{}}, nil
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Header: http.Header{}}, nil
}

type benchCluster struct{}

func (c benchCluster) Review(_ context.Context, token string) (string, string, error) {
	if token == "coordinator" {
		return "sys", "coordinator", nil
	}
	return "web", token, nil
}
func (benchCluster) Sealable(context.Context, string, string, string) error { return nil }
func (benchCluster) Fetchable(context.Context, string, string, string, string) (Source, error) {
	return Source{}, nil
}

type discard struct {
	h    http.Header
	code int
	n    int
}

func (d *discard) Header() http.Header         { return d.h }
func (d *discard) WriteHeader(c int)           { d.code = c }
func (d *discard) Write(b []byte) (int, error) { d.n += len(b); return len(b), nil }

type bench struct {
	handler        http.Handler
	server         *Server
	newest, oldest string // point IDs
	part           ObjectRef
	manifest       int
	points         []string // every run's point ID, oldest first
	store          *benchStore
	log            *bytes.Buffer
}

// doubledReference and noParts damage a manifest's reference list and its part counts.
func doubledReference(m *repository.Manifest) { m.References[1] = m.References[0] }
func noParts(m *repository.Manifest)          { m.ReferencePartCounts[1] = 0 }

// damage rewrites the newest run's manifest as break leaves it and answers its new point ID.
func (b *bench) damage(tb testing.TB, breakIt func(*repository.Manifest)) string {
	var key string
	for _, k := range b.store.keys {
		if strings.HasSuffix(k, repository.ManifestName) {
			key = k
		}
	}
	file := filepath.Join(b.store.dir, strings.ReplaceAll(key, "/", "_"))
	data, err := os.ReadFile(file)
	if err != nil {
		tb.Fatal(err)
	}
	var m repository.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		tb.Fatal(err)
	}
	breakIt(&m)
	if data, err = json.MarshalIndent(&m, "", " "); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		tb.Fatal(err)
	}
	b.store.size[key] = int64(len(data))
	return repository.PointID(data)
}

// newBench is a broker over runs points of one data set, each manifest referencing references objects.
func newBench(tb testing.TB, references, runs int) *bench {
	d := repository.DataSet{Cluster: "steel", Namespace: "web", Name: "db"}
	st := &benchStore{dir: tb.TempDir(), size: map[string]int64{}}
	if dir := os.Getenv("MEMORY_FIXTURES"); dir != "" {
		st.dir = dir
	}
	put := func(key string, body []byte) {
		st.size[key] = int64(len(body))
		// kept from an earlier run, so that a measured cgroup is charged none of their page cache
		if info, err := os.Stat(filepath.Join(st.dir, strings.ReplaceAll(key, "/", "_"))); err == nil && info.Size() == int64(len(body)) {
			return
		}
		if err := os.WriteFile(filepath.Join(st.dir, strings.ReplaceAll(key, "/", "_")), body, 0o600); err != nil {
			tb.Fatal(err)
		}
	}
	out := &bench{store: st, log: &bytes.Buffer{}}
	refs, counts := make([]string, references), make([]int, references)
	for i := range refs {
		sum := sha256.Sum256(fmt.Append(nil, i))
		refs[i], counts[i] = fmt.Sprintf("%x", sum[:16]), 1
	}
	slices.Sort(refs) // as a seal records them (worker.chunkReferences)
	out.part = ObjectRef{Name: repository.ObjectPartName(refs[0], 0), VersionID: "v"}
	for run := range runs {
		id := fmt.Sprintf("202612%02dt040000z", run+1)
		dir, err := d.BackupDir(id)
		if err != nil {
			tb.Fatal(err)
		}
		m := &repository.Manifest{Format: repository.Format, Kind: repository.KindProcedure, DataSet: d, Run: id, Tier: "T2",
			Recipients: []string{"age1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqsabcde"},
			Payload:    repository.Payload{Format: repository.PointArchive, Parts: []repository.Part{{Name: repository.PartName(0), Size: 1, SHA256: "x"}}},
			References: refs, ReferencePartCounts: counts}
		catalog, evidence := []byte("{}"), []byte("{}")
		put(dir+repository.CatalogName, catalog)
		put(dir+repository.EvidenceName, evidence)
		put(dir+repository.PartName(0), []byte("x"))
		m.Checks = map[string]string{"catalog": repository.PointID(catalog), "evidence": repository.PointID(evidence)}
		data, err := json.MarshalIndent(m, "", " ")
		if err != nil {
			tb.Fatal(err)
		}
		put(dir+repository.ManifestName, data)
		out.manifest = len(data)
		out.points = append(out.points, repository.PointID(data))
		if run == 0 {
			out.oldest = repository.PointID(data)
		}
		out.newest = repository.PointID(data)
	}
	for k := range st.size {
		st.keys = append(st.keys, k)
	}
	sort.Strings(st.keys)
	keys := tb.TempDir()
	os.MkdirAll(filepath.Join(keys, "s"), 0o700)
	os.WriteFile(filepath.Join(keys, "s", "access_key"), []byte("a"), 0o600)
	os.WriteFile(filepath.Join(keys, "s", "secret_key"), []byte("b"), 0o600)
	master := filepath.Join(keys, "master")
	os.WriteFile(master, bytes.Repeat([]byte("m"), 64), 0o600)
	out.server = &Server{Config: Config{Cluster: "steel", Site: "s", BackupBucket: "backups", ObjectBucket: "objects", LockDays: 3650, KeyDir: keys, MasterFile: master, ReadFor: time.Hour, Coordinator: "sys/coordinator"},
		Reviewer: benchCluster{}, Sealable: benchCluster{}, Fetchable: benchCluster{}, Now: func() time.Time { return time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC) },
		Log: slog.New(slog.NewTextHandler(out.log, nil)),
		Open: func(bucket string, key store.Credentials) (store.Store, error) {
			c := s3.New("r", func(b string) string { return "http://fake/" + b }, key)
			c.HTTP = &http.Client{Transport: st}
			return c.Bucket(bucket), nil
		}}
	out.handler = out.server.Handler(&platform.Registry{})
	return out
}

func (b *bench) request(tb testing.TB, name string) {
	path, token, body := "", "", any(nil)
	switch name {
	case "read-newest(seal)":
		path, token, body = "/v1/read", SealWorker, Read{DataSet: "db"}
	case "read-point(fetch)":
		path, token, body = "/v1/read", FetchWorker, Read{DataSet: "db", Point: b.newest}
	case "catalog-newest":
		path, token, body = "/v1/catalog", "coordinator", CatalogRequest{Namespace: "web", DataSet: "db", Point: b.newest}
	case "catalog-oldest":
		path, token, body = "/v1/catalog", "coordinator", CatalogRequest{Namespace: "web", DataSet: "db", Point: b.oldest}
	case "chain":
		path, token, body = "/v1/chain", "coordinator", CatalogRequest{Namespace: "web", DataSet: "db"}
	case "pick-oldest":
		path, token, body = "/v1/pick", "coordinator", PickRequest{Namespace: "web", DataSet: "db", Select: "oldest", Seed: "1", Before: time.Now()}
	case "objects-cold":
		b.forget(b.newest)
		fallthrough
	case "objects-cached":
		path, token, body = "/v1/objects", FetchWorker, Objects{DataSet: "db", Point: b.newest, Objects: []ObjectRef{b.part}}
	}
	data, _ := json.Marshal(body)
	r, _ := http.NewRequest("POST", path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+token)
	w := &discard{h: http.Header{}, code: 200}
	b.handler.ServeHTTP(w, r)
	if w.code != 200 {
		tb.Errorf("%s: %d", name, w.code)
	}
}

// forget drops one point from the objects cache and leaves the others, which a warm cache holds meanwhile.
func (b *bench) forget(point string) {
	b.server.points.mu.Lock()
	defer b.server.points.mu.Unlock()
	b.server.points.entries = slices.DeleteFunc(b.server.points.entries, func(e pointRefsEntry) bool { return strings.HasSuffix(e.key, point) })
}

func sample(names ...string) []uint64 {
	s := make([]metrics.Sample, len(names))
	for i, n := range names {
		s[i].Name = n
	}
	metrics.Read(s)
	out := make([]uint64, len(s))
	for i := range s {
		out[i] = s[i].Value.Uint64()
	}
	return out
}

// peak runs f and answers the most the runtime held during it, over what it held before: heap objects, and all memory
// not returned to the system (what GOMEMLIMIT counts).
func peak(f func()) (heap, total float64) {
	debug.FreeOSMemory()
	read := func() (uint64, uint64) {
		v := sample("/memory/classes/heap/objects:bytes", "/memory/classes/total:bytes", "/memory/classes/heap/released:bytes")
		return v[0], v[1] - v[2]
	}
	h0, t0 := read()
	var maxH, maxT atomic.Uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			h, t := read()
			maxH.Store(max(maxH.Load(), h))
			maxT.Store(max(maxT.Load(), t))
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Microsecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	return float64(maxH.Load()-h0) / (1 << 20), float64(maxT.Load()-min(t0, maxT.Load())) / (1 << 20)
}

func BenchmarkRequestMemory(bm *testing.B) {
	b := newBench(bm, benchReferences, benchRuns)
	bm.Logf("manifest %d bytes, %d references, %d runs", b.manifest, benchReferences, benchRuns)
	concurrent := func(names []string) func() {
		return func() {
			var wg sync.WaitGroup
			for _, n := range names {
				wg.Go(func() { b.request(bm, n) })
			}
			wg.Wait()
		}
	}
	one := []string{"read-newest(seal)", "read-point(fetch)", "catalog-newest", "catalog-oldest", "chain", "pick-oldest", "objects-cold", "objects-cached"}
	cases := map[string][]string{}
	order := []string{}
	add := func(name string, names ...string) { cases[name], order = names, append(order, name) }
	for _, n := range one {
		add("one/"+n, n)
	}
	for _, n := range []int{2, 4} {
		add(fmt.Sprintf("%dx/read-newest", n), slicesRepeat("read-newest(seal)", n)...)
	}
	add("incident/2read+2catalog", "read-newest(seal)", "read-point(fetch)", "catalog-newest", "catalog-newest")
	add("eight", "read-newest(seal)", "read-newest(seal)", "read-point(fetch)", "read-point(fetch)", "catalog-newest", "catalog-newest", "chain", "objects-cold")
	for _, name := range order {
		bm.Run(name, func(bm *testing.B) {
			var heap, total, live float64
			for range bm.N {
				// the live peak: collect eagerly, so that garbage hardly counts
				old := debug.SetGCPercent(5)
				h, _ := peak(concurrent(cases[name]))
				debug.SetGCPercent(old)
				_, t := peak(concurrent(cases[name]))
				heap, total = max(heap, h), max(total, t)
				debug.FreeOSMemory()
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				live = float64(m.HeapAlloc)
			}
			_ = live
			bm.ReportMetric(heap, "peak-live-MiB")
			bm.ReportMetric(total, "peak-held-MiB")
		})
	}
	bm.Run("retained/objects-cache-4-points", func(bm *testing.B) {
		for range bm.N {
			b.server.points.entries = nil
			runtime.GC()
			h0 := sample("/memory/classes/heap/objects:bytes")[0]
			for _, point := range b.points[len(b.points)-PointRefsKept:] {
				b.newest = point
				b.request(bm, "objects-cached")
			}
			runtime.GC()
			runtime.GC()
			bm.ReportMetric(float64(sample("/memory/classes/heap/objects:bytes")[0]-h0)/(1<<20), "retained-MiB")
			b.server.points.entries = nil
			b.newest = b.points[len(b.points)-1]
		}
	})
	bm.Run("retained/objects-cache-1-point", func(bm *testing.B) {
		for range bm.N {
			b.server.points.entries = nil
			runtime.GC()
			h0 := sample("/memory/classes/heap/objects:bytes")[0]
			b.request(bm, "objects-cold")
			runtime.GC()
			runtime.GC()
			bm.ReportMetric(float64(sample("/memory/classes/heap/objects:bytes")[0]-h0)/(1<<20), "retained-MiB")
			b.server.points.entries = nil
		}
	})
}

func slicesRepeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// TestMemoryCase serves the requests MEMORY_CASE names, at once and MEMORY_ROUNDS times, and prints the most memory
// its cgroup held: run it in a cgroup with the broker's limit.
func TestMemoryCase(t *testing.T) {
	name := os.Getenv("MEMORY_CASE")
	if name == "" {
		t.Skip("MEMORY_CASE names no case")
	}
	b := newBench(t, benchReferences, benchRuns)
	// MEMORY_WARM=1: the references of PointRefsKept points are cached, as after that many restore tests
	if os.Getenv("MEMORY_WARM") != "" {
		newest := b.newest
		for _, point := range b.points[len(b.points)-PointRefsKept-1 : len(b.points)-1] {
			b.newest = point
			b.request(t, "objects-cached")
		}
		b.newest = newest
	}
	debug.FreeOSMemory()
	self, _ := os.ReadFile("/proc/self/cgroup")
	group := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(self), "0::"))
	// forget what making the fixtures took
	peakFile, err := os.OpenFile(group+"/memory.peak", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peakFile.WriteString("reset\n"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, n := range strings.Split(name, ",") {
		wg.Go(func() { b.request(t, n) })
	}
	wg.Wait()
	buf := make([]byte, 32)
	n, _ := peakFile.ReadAt(buf, 0)
	v, _ := strconv.Atoi(strings.TrimSpace(string(buf[:n])))
	fmt.Printf("CGROUP %s peak %.0f MiB\n", name, float64(v)/(1<<20))
}

// An answer that grants nothing from a point's references costs a small multiple of its manifest, however many objects
// it references: their names as text, and the manifest sent twice, took the broker's memory limit when several requests
// came at once.
func TestARequestThatNeedsNoReferencesAllocatesLittleBeyondItsManifest(t *testing.T) {
	b := newBench(t, 40_000, 2)
	for request, times := range map[string]uint64{
		// the manifest once, and once more as base64 in a buffer that grows to it
		"read-newest(seal)": 4, "read-point(fetch)": 4, "catalog-newest": 4, "chain": 4, "pick-oldest": 4,
	} {
		b.request(t, request)
		// twice, so that no pooled buffer of an earlier answer remains
		runtime.GC()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		b.request(t, request)
		runtime.ReadMemStats(&after)
		got := after.TotalAlloc - before.TotalAlloc
		t.Logf("%s: %.1f times its manifest", request, float64(got)/float64(b.manifest))
		if got > times*uint64(b.manifest) {
			t.Errorf("%s allocated %d KiB for a manifest of %d KiB, want at most %d times it", request, got>>10, b.manifest>>10, times)
		}
	}
}
