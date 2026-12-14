package worker_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/stream"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// streamCatalog is the frozen catalog of a procedure whose capture step writes the artifact objects on its standard
// output and the file meta.json into /point itself.
const streamCatalog = `{"version":1,"procedure":{"spec":{"artifacts":{"objects":{"path":"/point/objects.tar"},"meta":{"path":"/point/meta.json"}},` +
	`"actions":{"capture":[{"exec":["capture"],"stdout":{"artifact":"objects"}}]}}}}`

// generated is n bytes like a database dump, made as they are read: a test's artifact that no buffer of the test holds.
type generated struct {
	r    *rand.Rand
	left int64
	line []byte
}

func newGenerated(seed uint64, n int64) *generated {
	return &generated{r: rand.New(rand.NewPCG(seed, seed)), left: n}
}

func (g *generated) Read(p []byte) (int, error) {
	if g.left == 0 {
		return 0, io.EOF
	}
	n := 0
	for n < len(p) && g.left > 0 {
		if len(g.line) == 0 {
			g.line = fmt.Appendf(nil, "%d\torder-%08x\t%d.%02d\tshipped\n", g.r.Uint32(), g.r.Uint32(), g.r.IntN(10000), g.r.IntN(100))
		}
		k := copy(p[n:], g.line[:min(int64(len(g.line)), g.left)])
		g.line, g.left, n = g.line[k:], g.left-int64(k), n+k
	}
	return n, nil
}

// volume is a run volume a test holds to a size it never sees exceeded: a watcher adds up its files every few
// milliseconds while the test runs.
type volume struct {
	dir  string
	most atomic.Int64
	stop func()
}

func newVolume(t *testing.T, subdirs ...string) *volume {
	t.Helper()
	v := &volume{dir: t.TempDir()}
	for _, d := range subdirs {
		if err := os.MkdirAll(filepath.Join(v.dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var used int64
			_ = filepath.WalkDir(v.dir, func(_ string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if info, err := d.Info(); err == nil {
						used += info.Size()
					}
				}
				return nil
			})
			for m := v.most.Load(); used > m && !v.most.CompareAndSwap(m, used); m = v.most.Load() {
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	v.stop = func() { cancel(); <-done }
	t.Cleanup(v.stop)
	return v
}

func (v *volume) path(p string) string { return filepath.Join(v.dir, p) }

// serving runs a stream server until the test's end and returns a function that stops it and answers its error.
func serving(t *testing.T, serve func(ctx context.Context) error) func() error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx) }()
	var once sync.Once
	var err error
	stop := func() error {
		once.Do(func() { cancel(); err = <-done })
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

// streamPlatform is a seal platform whose Backup is capturing.
func streamPlatform(t *testing.T) *platform {
	t.Helper()
	p := start(t)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "web-app-fetch": "web-app/yoink-fetch"}
	p.server.Sealable = captured{"web-app/orders/orders-20261127t1200z": true}
	// the offline restore reads the chunks by version, as a restore key does
	objects := p.srv.Buckets[siteAObjects]
	objects.Policy["admin"] = append(objects.Policy["admin"], s3test.GetVersion, s3test.ListVersions)
	return p
}

// capture writes an artifact through a capture stream as a capture step's runner does, and answers what it wrote.
func capture(t *testing.T, streams string, r io.Reader) (procedure.Input, error) {
	t.Helper()
	s, err := stream.Dir(streams).Open(t.Context(), stream.Request{Direction: stream.Capture, Path: "/point/objects.tar"})
	if err != nil {
		return procedure.Input{}, err
	}
	wrote := stream.NewCounter()
	_, werr := io.Copy(io.MultiWriter(s, wrote), r)
	_ = s.Close()
	res, _, err := s.Result(t.Context())
	if err = errors.Join(werr, err, res.Err()); err != nil {
		return procedure.Input{}, err
	}
	w := wrote.Result()
	if res.Bytes != w.Bytes || res.Digest != w.Digest {
		return procedure.Input{}, fmt.Errorf("the seal took %+v of %+v", res, w)
	}
	return procedure.Input{Path: "/point/objects.tar", Bytes: w.Bytes, Digest: w.Digest}, nil
}

// An artifact many times larger than the run volume captures, seals, restore-tests and restores offline: it streams
// into the seal while its step writes it and out of the fetch while a step reads it, and neither run volume ever holds
// more than the small files the steps wrote into /point themselves and the stream records.
func TestAnArtifactLargerThanTheRunVolumeCapturesSealsAndRestoresInStreams(t *testing.T) {
	const size, limit = 12 << 20, 1 << 20
	p := streamPlatform(t)
	capturing := newVolume(t, "point", "streams", "records")
	meta := []byte(`{"format":2}`)
	if err := os.WriteFile(capturing.path("point/meta.json"), meta, 0o600); err != nil {
		t.Fatal(err)
	}
	seal := p.job(t, "web-app-seal")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: capturing.path("streams"), Records: capturing.path("records")})
	})
	artifact, err := capture(t, capturing.path("streams"), newGenerated(1, size))
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: capturing.path("point"), Records: capturing.path("records"),
		Catalog: []byte(streamCatalog), Evidence: []procedure.Input{artifact, {Path: "/point/meta.json", Bytes: int64(len(meta)), Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(meta))}}})
	if err != nil {
		t.Fatal(err)
	}
	capturing.stop()
	if most := capturing.most.Load(); most > limit {
		t.Fatalf("the capture's run volume held %d bytes of a %d-byte artifact", most, size)
	}
	if sealed.Bytes != size+int64(len(meta)) {
		t.Fatalf("sealed %+v", sealed)
	}

	// the restore test: the fetch writes meta.json alone, and a step reads the artifact from the fetch's stream server
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	restoring := newVolume(t, "point", "fetch", "streams")
	fetch := p.job(t, "web-app-fetch")
	fetched, err := fetch.Fetch(t.Context(), worker.FetchInput{Point: sealed.Point, Dir: restoring.path("point"), Out: restoring.path("fetch")})
	if err != nil || fetched.Files != 2 {
		t.Fatalf("%+v %v", fetched, err)
	}
	if entries, _ := os.ReadDir(restoring.path("point")); len(entries) != 1 || entries[0].Name() != "meta.json" {
		t.Fatalf("the fetch wrote %v", entries)
	}
	stopServe := serving(t, func(ctx context.Context) error {
		return fetch.ServeRestore(ctx, sealed.Point, restoring.path("streams"))
	})
	s, err := stream.Dir(restoring.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Restore, Path: "/point/objects.tar"})
	if err != nil {
		t.Fatal(err)
	}
	read := stream.NewCounter()
	if _, err := io.Copy(read, s); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, ok, err := s.Result(t.Context()); err != nil || !ok || r.Err() != nil || read.Result() != (stream.Result{Bytes: artifact.Bytes, Digest: artifact.Digest}) {
		t.Fatalf("the restore stream: %+v %v %v, read %+v", r, ok, err, read.Result())
	}
	if err := stopServe(); err != nil {
		t.Fatal(err)
	}
	restoring.stop()
	if most := restoring.most.Load(); most > limit {
		t.Fatalf("the restore's run volume held %d bytes of a %d-byte artifact", most, size)
	}

	// the offline restore writes the point's tar, its output, with the artifact as captured
	dir := t.TempDir()
	tarPath := offlineRestore(t, p, dir)
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	found := false
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == "point/objects.tar" {
			got := stream.NewCounter()
			if _, err := io.Copy(got, tr); err != nil || got.Result() != (stream.Result{Bytes: artifact.Bytes, Digest: artifact.Digest}) {
				t.Fatalf("the offline restore's artifact: %+v %v", got.Result(), err)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("the offline restore wrote no artifact")
	}
}

// offlineRestore restores the data set's newest point with `yoink --offline restore` into dir and answers its tar.
func offlineRestore(t *testing.T, p *platform, dir string) string {
	t.Helper()
	identity := filepath.Join(dir, "escrow")
	if err := os.WriteFile(identity, []byte(p.escrow.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	env := &offline.Env{Out: &out, Err: &out, Version: "test", Now: time.Now,
		Open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			c := p.srv.Client(spec.Region, creds.AccessKey)
			c.Creds = creds
			return c.Bucket(spec.Bucket), nil
		},
		Secret: func(string) (string, error) { return "", nil },
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "admin", "AWS_SECRET_ACCESS_KEY": "a"}[k]
		},
	}
	if code := offline.Main(t.Context(), []string{"restore", "web-app/orders", "--bucket", "region-a/" + siteABackups, "--object-bucket", "region-a/" + siteAObjects,
		"--region-endpoint", "region-a=https://s3.region-a.example.com", "--to", dir, "--identity", identity}, env); code != 0 {
		t.Fatalf("offline restore: exit %d\n%s", code, out.String())
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.tar"))
	if len(matches) != 1 {
		t.Fatalf("the offline restore wrote %v:\n%s", matches, out.String())
	}
	return matches[0]
}

// A step that fails while it streams leaves a record of what its stream took, which no point ever holds: a seal whose
// evidence names the whole artifact finds no record of it and writes no manifest.
func TestAStreamOfAFailedStepIsNeverSealed(t *testing.T) {
	p := streamPlatform(t)
	v := newVolume(t, "point", "streams", "records")
	seal := p.job(t, "web-app-seal")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records")})
	})
	whole := newGenerated(2, 6<<20)
	wholeSum := stream.NewCounter()
	_, _ = io.Copy(wholeSum, newGenerated(2, 6<<20))
	// the step writes half of it and fails
	s, err := stream.Dir(v.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Capture, Path: "/point/objects.tar"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(s, whole, 3<<20); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, _, err := s.Result(t.Context()); err != nil || r.Bytes != 3<<20 {
		t.Fatalf("%+v %v", r, err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	w := wholeSum.Result()
	_, err = seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Records: v.path("records"),
		Catalog: []byte(streamCatalog), Evidence: []procedure.Input{{Path: "/point/objects.tar", Bytes: w.Bytes, Digest: w.Digest}}})
	if err == nil || !strings.Contains(err.Error(), "objects.tar") {
		t.Fatalf("sealed a point of a failed stream: %v", err)
	}
	for _, k := range p.srv.Keys(siteABackups) {
		if strings.HasSuffix(k, repository.ManifestName) {
			t.Fatalf("a manifest was written: %s", k)
		}
	}
}

// A repository that refuses the stream's chunks ends the stream with the seal's failure, which stops the step's
// writes, and the stream server ends failed: no later stream of the run could be stored.
func TestASealThatCannotStoreEndsTheStreamAndItself(t *testing.T) {
	p := streamPlatform(t)
	v := newVolume(t, "point", "streams", "records")
	seal := p.job(t, "web-app-seal")
	// the store refuses every write of the objects repository
	seal.HTTP = &http.Client{Transport: refusing{http.DefaultTransport}}
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records")})
	})
	_, err := capture(t, v.path("streams"), seeded(3, 16<<20))
	if err == nil {
		t.Fatal("a stream the repository refused succeeded")
	}
	if err := stop(); err == nil {
		t.Fatal("the stream server ended without its failure")
	}
}

// refusing answers every PUT with 403, as a store that takes no write does.
type refusing struct{ next http.RoundTripper }

func (r refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPut {
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
	}
	return r.next.RoundTrip(req)
}

// A restore stream whose chunk does not match the point's index ends before the chunk reaches the step, with the
// failure as a mismatch: what the step read is a part of the artifact as captured, never another byte.
func TestARestoreStreamEndsAtAChunkThatDoesNotMatch(t *testing.T) {
	p := streamPlatform(t)
	v := newVolume(t, "point", "streams", "records")
	seal := p.job(t, "web-app-seal")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records")})
	})
	artifact, err := capture(t, v.path("streams"), seeded(4, 12<<20))
	if err != nil {
		t.Fatal(err)
	}
	_ = stop()
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Records: v.path("records"),
		Catalog: []byte(streamCatalog), Evidence: []procedure.Input{artifact}})
	if err != nil {
		t.Fatal(err)
	}
	// a stored chunk changes in the objects repository
	changed := false
	for _, k := range p.srv.Keys(siteAObjects) {
		if strings.HasSuffix(k, ".age") && !changed {
			o := p.srv.Object(siteAObjects, k)
			o.Body[len(o.Body)-1] ^= 1
			changed = true
		}
	}
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	fetch := p.job(t, "web-app-fetch")
	restoring := newVolume(t, "streams")
	serving(t, func(ctx context.Context) error {
		return fetch.ServeRestore(ctx, sealed.Point, restoring.path("streams"))
	})
	s, err := stream.Dir(restoring.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Restore, Path: "/point/objects.tar"})
	if err != nil {
		t.Fatal(err)
	}
	var read bytes.Buffer
	_, _ = io.Copy(&read, s)
	_ = s.Close()
	r, ok, err := s.Result(t.Context())
	var failed *stream.Failed
	if err != nil || !ok || !errors.As(r.Err(), &failed) || failed.Class != string(failure.VerifyMismatch) || int64(read.Len()) >= artifact.Bytes {
		t.Fatalf("%+v %v %v after %d bytes", r, ok, err, read.Len())
	}
	whole, _ := io.ReadAll(seeded(4, 12<<20))
	if !bytes.HasPrefix(whole, read.Bytes()) {
		t.Fatal("the step read a byte the capture did not write")
	}
}

// delayed answers every GET after a delay, as a store far away does.
type delayed struct {
	next  http.RoundTripper
	delay time.Duration
}

func (d delayed) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		time.Sleep(d.delay)
	}
	return d.next.RoundTrip(req)
}

// A restore's stream server logs a summary of its chunk reads while it serves a step: the reads, their store's
// latency as the time to first byte, and the protocol.
func TestARestoresStreamServerLogsItsChunkReads(t *testing.T) {
	p := streamPlatform(t)
	v := newVolume(t, "point", "streams", "records")
	seal := p.job(t, "web-app-seal")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records")})
	})
	artifact, err := capture(t, v.path("streams"), seeded(6, 12<<20))
	if err != nil {
		t.Fatal(err)
	}
	_ = stop()
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Records: v.path("records"),
		Catalog: []byte(streamCatalog), Evidence: []procedure.Input{artifact}})
	if err != nil {
		t.Fatal(err)
	}
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	fetch := p.job(t, "web-app-fetch")
	const delay = 20 * time.Millisecond
	fetch.HTTP = &http.Client{Transport: delayed{http.DefaultTransport, delay}}
	var logged bytes.Buffer // read once the server ended
	fetch.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	fetch.ReadSummaryEvery = 10 * time.Millisecond
	restoring := newVolume(t, "streams")
	stopServe := serving(t, func(ctx context.Context) error {
		return fetch.ServeRestore(ctx, sealed.Point, restoring.path("streams"))
	})
	s, err := stream.Dir(restoring.path("streams")).Open(t.Context(), stream.Request{Direction: stream.Restore, Path: "/point/objects.tar"})
	if err != nil {
		t.Fatal(err)
	}
	read := stream.NewCounter()
	if _, err := io.Copy(read, s); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, ok, err := s.Result(t.Context()); err != nil || !ok || r.Err() != nil || read.Result().Digest != artifact.Digest {
		t.Fatalf("the restore stream: %+v %v %v", r, ok, err)
	}
	if err := stopServe(); err != nil {
		t.Fatal(err)
	}
	var reads float64
	for line := range strings.Lines(logged.String()) {
		var entry struct {
			Msg         string             `json:"msg"`
			Reads       float64            `json:"reads"`
			FirstByteMs map[string]float64 `json:"firstByteMs"`
			Protocols   string             `json:"protocols"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Msg != "a restore's chunk reads" || entry.Reads == 0 {
			continue
		}
		reads += entry.Reads
		if entry.FirstByteMs["p50"] < float64(delay.Milliseconds()) || !strings.HasPrefix(entry.Protocols, "HTTP/1.1=") {
			t.Fatalf("a summary: %s", line)
		}
	}
	if reads == 0 {
		t.Fatalf("the stream server logged no summary of its reads:\n%s", logged.String())
	}
}

// A capture stream holds the same memory however large its artifact, and a slow repository holds the step back
// instead: the pipe, one chunk twice in the chunker and a batch and its sealed copy per object worker.
func TestACaptureStreamsMemoryDoesNotGrowWithItsArtifact(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 288 MiB")
	}
	peak := func(size int64) uint64 {
		p := streamPlatform(t)
		v := newVolume(t, "streams", "records")
		seal := p.job(t, "web-app-seal")
		// a slow store that keeps nothing: each write takes a while, and the test's memory holds no stored chunk
		seal.HTTP = &http.Client{Transport: &blackHole{next: http.DefaultTransport, delay: 20 * time.Millisecond}}
		stop := serving(t, func(ctx context.Context) error {
			return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records"),
				Compression: repository.Compression{Algorithm: repository.CompressionNone}})
		})
		// what the stream holds: the heap that is live after a collection, while the stream runs
		live := func() uint64 {
			var m runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&m)
			return m.HeapAlloc
		}
		base := live()
		var most atomic.Uint64
		done := make(chan struct{})
		go func() {
			for {
				if used := live(); used > base && used-base > most.Load() {
					most.Store(used - base)
				}
				select {
				case <-done:
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}()
		// incompressible bytes, which every chunk of reaches the store
		if _, err := capture(t, v.path("streams"), seeded(uint64(size), size)); err != nil {
			t.Fatal(err)
		}
		close(done)
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		return most.Load()
	}
	// both fill the pipeline: the chunker and every object worker with a batch and its sealed copy
	smaller, larger := peak(96<<20), peak(192<<20)
	t.Logf("the capture's live heap grew by %d MiB for 96 MiB and by %d MiB for 192 MiB", smaller>>20, larger>>20)
	if larger > 160<<20 || larger > smaller+32<<20 {
		t.Fatalf("the capture's live heap grew by %d MiB for 192 MiB, by %d MiB for 96 MiB", larger>>20, smaller>>20)
	}
}

// seeded is n random bytes of a seed, which compress to nothing.
func seeded(seed uint64, n int64) io.Reader {
	return io.LimitReader(randReader{rand.New(rand.NewPCG(seed, 5))}, n)
}

type randReader struct{ r *rand.Rand }

func (r randReader) Read(p []byte) (int, error) {
	var word [8]byte
	for i := 0; i < len(p); i += 8 {
		binary.LittleEndian.PutUint64(word[:], r.r.Uint64())
		copy(p[i:], word[:])
	}
	return len(p), nil
}

// blackHole answers every PUT after a pause with a version, keeping nothing of its body.
type blackHole struct {
	next  http.RoundTripper
	delay time.Duration
	n     atomic.Int64
}

func (b *blackHole) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPut {
		return b.next.RoundTrip(req)
	}
	_, _ = io.Copy(io.Discard, req.Body)
	_ = req.Body.Close()
	time.Sleep(b.delay)
	h := http.Header{}
	h.Set("X-Amz-Version-Id", fmt.Sprintf("v%d", b.n.Add(1)))
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: h, Request: req}, nil
}

// A fetch for a Restore that writes a store people use reads every chunk of the point's artifacts once before it ends,
// discarding the bytes, so a chunk found broken near an artifact's end fails it before any step reads the point. A
// restore test's fetch leaves the artifacts to the steps' streams.
func TestAFetchThatVerifiesFailsOnABrokenChunkBeforeAnyStep(t *testing.T) {
	p := streamPlatform(t)
	v := newVolume(t, "point", "streams", "records")
	seal := p.job(t, "web-app-seal")
	stop := serving(t, func(ctx context.Context) error {
		return seal.ServeCapture(ctx, worker.StreamInput{Backup: "orders-20261127t1200z", Streams: v.path("streams"), Records: v.path("records")})
	})
	artifact, err := capture(t, v.path("streams"), seeded(6, 12<<20))
	if err != nil {
		t.Fatal(err)
	}
	_ = stop()
	sealed, err := seal.Seal(t.Context(), worker.SealInput{Backup: "orders-20261127t1200z", Point: v.path("point"), Records: v.path("records"),
		Catalog: []byte(streamCatalog), Evidence: []procedure.Input{artifact}})
	if err != nil {
		t.Fatal(err)
	}
	p.server.Fetchable = restorable{"web-app/orders/" + sealed.Point: true}
	fetch := p.job(t, "web-app-fetch")
	in := func() worker.FetchInput {
		return worker.FetchInput{Point: sealed.Point, Dir: t.TempDir(), Out: t.TempDir()}
	}
	verified := in()
	verified.VerifyArtifacts = true
	if _, err := fetch.Fetch(t.Context(), verified); err != nil {
		t.Fatalf("an intact point: %v", err)
	}
	// the chunk the artifact ends with changes in the objects repository
	x := indexOf(t, p, sealed)
	last := x.Chunks[x.Files[0].Chunks[len(x.Files[0].Chunks)-1]]
	for _, k := range p.srv.Keys(siteAObjects) {
		if strings.Contains(k, last.ID) {
			o := p.srv.Object(siteAObjects, k)
			o.Body[len(o.Body)-1] ^= 1
		}
	}
	if _, err := fetch.Fetch(t.Context(), in()); err != nil {
		t.Fatalf("a restore test's fetch reads no artifact: %v", err)
	}
	if _, err := fetch.Fetch(t.Context(), verified); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("a broken chunk at the artifact's end: %v (%q)", err, failure.ClassOf(err))
	}
}

// indexOf is a sealed point's chunk index, read from the repository with the escrowed key.
func indexOf(t *testing.T, p *platform, sealed worker.Sealed) *repository.ChunkIndex {
	t.Helper()
	ds := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}
	key := func(name string) string {
		k, err := ds.ObjectKey(sealed.Run, name)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	m, err := repository.ReadManifest(p.srv.Object(siteABackups, key(repository.ManifestName)).Body)
	if err != nil {
		t.Fatal(err)
	}
	get := func(_ context.Context, name string) ([]byte, error) {
		return p.srv.Object(siteABackups, key(name)).Body, nil
	}
	var archive bytes.Buffer
	if err := repository.Fetch(t.Context(), get, m, &archive, p.escrow); err != nil {
		t.Fatal(err)
	}
	contents, err := repository.ReadPointArchive(&archive, m.Checks)
	if err != nil {
		t.Fatal(err)
	}
	return contents.Index
}
