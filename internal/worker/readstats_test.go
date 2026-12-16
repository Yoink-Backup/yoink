package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// The summary of a window of reads holds their rate, the median and 90th percentile of each time, the protocols, the
// new and reused connections, the most reads in flight and the time the stream waited on its pipe.
func TestAReadSummaryAggregatesTheWindowsReads(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	s := newReadStats(start)
	for i := 1; i <= 10; i++ {
		s.begin()
		ms := time.Duration(i) * time.Millisecond
		proto := "HTTP/1.1"
		if i > 7 {
			proto = "HTTP/2.0"
		}
		s.read(partRead{grantWait: ms, firstByte: 10 * ms, body: 100 * ms, decrypt: ms / 2, proto: proto, reused: i%2 == 0, bytes: 1 << 20})
		s.decompressed(2 * ms)
	}
	for range 3 {
		s.end()
	}
	s.wrote(4<<20, 1500*time.Millisecond)
	s.wrote(1<<20, 500*time.Millisecond)

	sum := s.take(start.Add(2 * time.Second))
	want := readSummary{
		Seconds: 2, Reads: 10, ReadsPerSecond: 5, MBps: 10 * (1 << 20) / 2 / 1e6, ServedMBps: 5 * (1 << 20) / 2 / 1e6,
		InFlight: 7, MostInFlight: 10,
		GrantWait:  quantiles{P50: 5 * time.Millisecond, P90: 9 * time.Millisecond},
		FirstByte:  quantiles{P50: 50 * time.Millisecond, P90: 90 * time.Millisecond},
		Body:       quantiles{P50: 500 * time.Millisecond, P90: 900 * time.Millisecond},
		Decrypt:    quantiles{P50: 2500 * time.Microsecond, P90: 4500 * time.Microsecond},
		Decompress: quantiles{P50: 10 * time.Millisecond, P90: 18 * time.Millisecond},
		Protocols:  map[string]int{"HTTP/1.1": 7, "HTTP/2.0": 3}, NewConnections: 5, ReusedConnections: 5,
		PipeBlocked: 2 * time.Second,
	}
	if fmt.Sprint(sum) != fmt.Sprint(want) {
		t.Fatalf("the summary:\n got %+v\nwant %+v", sum, want)
	}
	// the next window starts empty, with the reads still in flight
	next := s.take(start.Add(3 * time.Second))
	if next.Reads != 0 || next.InFlight != 7 || next.MostInFlight != 7 || next.PipeBlocked != 0 || len(next.Protocols) != 0 || next.idle() {
		t.Fatalf("the next window: %+v", next)
	}
	for range 7 {
		s.end()
	}
	if last := s.take(start.Add(4 * time.Second)); !last.idle() {
		t.Fatalf("a window without reads, reads in flight or a blocked pipe is idle: %+v", last)
	}
}

// A dial counts into the window it completes in, whichever read it served.
func TestAReadSummaryCountsTheConnectionsTheReadsDialed(t *testing.T) {
	s := newReadStats(time.Unix(1_800_000_000, 0))
	m := &partRead{}
	trace := s.trace(m, time.Now())
	trace.ConnectDone("tcp", "", nil)
	trace.ConnectDone("tcp", "", io.ErrUnexpectedEOF)
	trace.ConnectDone("tcp", "", nil)
	if sum := s.take(time.Unix(1_800_000_001, 0)); sum.Dials != 2 {
		t.Fatalf("counted %d dials of 2", sum.Dials)
	}
}

// A window of more reads than it keeps samples of still counts every read, and its percentiles stay those of its reads.
func TestAReadSummaryKeepsABoundedSampleOfItsTimes(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	s := newReadStats(start)
	const n = 5 * maxSamples
	for i := range n {
		s.read(partRead{firstByte: time.Duration(i%100+1) * time.Millisecond, proto: "HTTP/1.1"})
	}
	if len(s.w.firstByte.kept) != maxSamples {
		t.Fatalf("kept %d samples of %d reads", len(s.w.firstByte.kept), n)
	}
	sum := s.take(start.Add(time.Second))
	if sum.Reads != n || sum.FirstByte.P50 < 40*time.Millisecond || sum.FirstByte.P50 > 60*time.Millisecond ||
		sum.FirstByte.P90 < 85*time.Millisecond || sum.FirstByte.P90 > 95*time.Millisecond {
		t.Fatalf("the summary of %d reads: %+v", n, sum)
	}
}

// readPoint is a point of one file of chunks stored at an object server, and its broker: a restore's reads end to end
// through a Job's HTTP client, without a platform.
type readPoint struct {
	x      *repository.ChunkIndex
	data   []byte
	objs   *objectServer
	broker *httptest.Server
}

// objectServer serves stored parts by name after holding each request for delay, and counts the requests it serves
// at once and the connections it took.
type objectServer struct {
	*httptest.Server
	parts       map[string][]byte
	delay       time.Duration
	now, most   atomic.Int64
	connections atomic.Int64
	// gate, when set, holds the first gate.want requests until all of them arrived (a barrier): the store then served
	// that many at once, or gate.missed counts the ones that waited in vain
	gate *barrier
}

// barrier releases its first want arrivals together once the last of them arrived, and lets every later one through.
type barrier struct {
	want    int64
	arrived atomic.Int64
	all     chan struct{}
	missed  atomic.Int64
}

func newBarrier(want int) *barrier { return &barrier{want: int64(want), all: make(chan struct{})} }

// wait holds an arrival until want arrived, at most for patience; it answers whether the barrier was reached.
func (b *barrier) wait(patience time.Duration) bool {
	switch n := b.arrived.Add(1); {
	case n == b.want:
		close(b.all)
		return true
	case n > b.want:
		return true
	}
	select {
	case <-b.all:
		return true
	case <-time.After(patience):
		b.missed.Add(1)
		return false
	}
}

func (o *objectServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := o.now.Add(1)
	defer o.now.Add(-1)
	for m := o.most.Load(); n > m && !o.most.CompareAndSwap(m, n); m = o.most.Load() {
	}
	if o.gate != nil {
		o.gate.wait(30 * time.Second)
	}
	body, ok := o.parts[strings.TrimPrefix(r.URL.Path, "/")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	select {
	case <-time.After(o.delay):
	case <-r.Context().Done():
		return
	}
	_, _ = w.Write(body)
}

// newReadPoint stores chunks chunks of size bytes, compressed, and serves them: over TLS when protocol is "h2" or
// "http/1.1", which the server then offers alone, else in plain HTTP.
func newReadPoint(t *testing.T, chunks, size int, delay time.Duration, protocol string) *readPoint {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	p := &readPoint{x: &repository.ChunkIndex{Chunker: repository.ChunkerName}, objs: &objectServer{parts: map[string][]byte{}, delay: delay}}
	r := rand.New(rand.NewPCG(1, 2))
	file := repository.ChunkedFile{Path: "objects.tar"}
	for i := range chunks {
		chunk := make([]byte, size)
		for k := range chunk {
			chunk[k] = byte('a' + r.IntN(4)) // compressible, as a dump is
		}
		stored, alg, err := repository.Compress(chunk, repository.DefaultCompression)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := repository.Seal(stored, []age.Recipient{id.Recipient()})
		if err != nil {
			t.Fatal(err)
		}
		oid := fmt.Sprintf("%032x", i)
		name := repository.ObjectPartName(oid, 0)
		sum, storedSum := sha256.Sum256(chunk), sha256.Sum256(stored)
		p.x.Chunks = append(p.x.Chunks, repository.Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(size), Compression: alg,
			StoredSize: int64(len(stored)), StoredSHA256: hex.EncodeToString(storedSum[:]), ID: oid,
			Parts: []repository.ObjectPart{{Name: name, VersionID: "v1", Size: int64(len(sealed)), SHA256: store.Checksum(sealed)}}})
		p.objs.parts[name] = sealed
		file.Chunks = append(file.Chunks, i)
		p.data = append(p.data, chunk...)
	}
	file.Size, file.Digest = int64(len(p.data)), fmt.Sprintf("sha256:%x", sha256.Sum256(p.data))
	p.x.Files = []repository.ChunkedFile{file}

	p.objs.Server = httptest.NewUnstartedServer(p.objs)
	p.objs.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			p.objs.connections.Add(1)
		}
	}
	switch protocol {
	case "h2":
		p.objs.EnableHTTP2 = true
		p.objs.StartTLS()
	case "http/1.1":
		p.objs.StartTLS()
	default:
		p.objs.Start()
	}
	t.Cleanup(p.objs.Close)
	p.broker = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req broker.Objects
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad JSON", http.StatusBadRequest)
			return
		}
		answer := broker.ObjectsAnswer{Identity: id.String(), Grants: map[string]store.Grant{}}
		for _, ref := range req.Objects {
			answer.Grants[ref.Name] = store.Grant{Method: http.MethodGet, URL: p.objs.URL + "/" + ref.Name, Expires: time.Now().Add(time.Hour)}
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(p.broker.Close)
	return p
}

// job is a fetch's Job that reads the point's objects through client.
func (p *readPoint) job(t *testing.T, client *http.Client, log *slog.Logger) *Job {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Job{Broker: &broker.Client{HTTP: p.broker.Client(), URL: p.broker.URL, TokenFile: token}, HTTP: client, DataSet: "orders",
		Now: time.Now, Log: log}
}

// serve writes the point's file to w as a restore stream does, its reads counted into stats, and checks what it wrote.
func (p *readPoint) serve(t *testing.T, j *Job, stats *readStats, w io.Writer) {
	t.Helper()
	d, err := repository.FileDownload(p.x, "objects.tar")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	r := &chunkReader{job: j, point: "point", stats: stats}
	n, err := r.serve(t.Context(), io.MultiWriter(&out, w), p.x, d)
	if err != nil || n != int64(len(p.data)) || !bytes.Equal(out.Bytes(), p.data) {
		t.Fatalf("served %d of %d bytes: %v", n, len(p.data), err)
	}
}

// slowWriter is a step that takes a while for each write it reads.
type slowWriter time.Duration

func (s slowWriter) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(s))
	return len(p), nil
}

// A restore's reads against an object store that answers after a delay show the delay as their time to first byte,
// the reads ahead in flight, the protocol and connections, and the time the stream waited on a slow step.
func TestARestoresReadSummaryShowsTheStoresLatency(t *testing.T) {
	const chunks, delay = 96, 30 * time.Millisecond
	p := newReadPoint(t, chunks, 64<<10, delay, "")
	p.objs.gate = newBarrier(repository.ReadAheadChunks) // the reads ahead are all in flight at one moment
	start := time.Now()
	stats := newReadStats(start)
	p.serve(t, p.job(t, &http.Client{}, nil), stats, slowWriter(2*time.Millisecond))
	sum := stats.take(time.Now())
	t.Logf("%+v", sum)
	if sum.Reads != chunks || sum.InFlight != 0 || sum.Protocols["HTTP/1.1"] != chunks || sum.NewConnections+sum.ReusedConnections != chunks ||
		sum.NewConnections == 0 || sum.Dials < sum.NewConnections {
		t.Fatalf("the summary counts %+v, the server took %d connections", sum, p.objs.connections.Load())
	}
	if sum.FirstByte.P50 < delay || sum.FirstByte.P90 < delay || sum.Decrypt.P50 <= 0 ||
		sum.Decompress.P50 <= 0 || sum.PipeBlocked < chunks*2*time.Millisecond || sum.MBps <= 0 || sum.ServedMBps <= 0 {
		t.Fatalf("the summary's times: %+v", sum)
	}
	if sum.MostInFlight != repository.ReadAheadChunks || p.objs.gate.missed.Load() != 0 {
		t.Fatalf("at most %d reads were in flight, not %d", sum.MostInFlight, repository.ReadAheadChunks)
	}
}

// A restore's stream server logs a summary of its reads once each interval while it reads, as one JSON line of
// numbers, protocols and counts: never a URL, an object's name or its data. It logs nothing while it is idle.
func TestARestoresStreamServerLogsASummaryOfItsReads(t *testing.T) {
	p := newReadPoint(t, 64, 64<<10, 20*time.Millisecond, "")
	var logged bytes.Buffer // read once the server ended
	j := p.job(t, &http.Client{}, slog.New(slog.NewJSONHandler(&logged, nil)))
	stats := newReadStats(time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		j.logReads(ctx, "point", stats, 10*time.Millisecond)
	}()
	p.serve(t, j, stats, io.Discard)
	time.Sleep(50 * time.Millisecond) // idle intervals
	cancel()
	<-done
	var reads int
	for line := range strings.Lines(logged.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("a log line %q: %v", line, err)
		}
		if entry["msg"] != readSummaryMessage {
			continue
		}
		reads += int(entry["reads"].(float64))
		for _, leak := range []string{p.objs.URL, "objects/", "127.0.0.1"} {
			if strings.Contains(line, leak) {
				t.Fatalf("the summary names %q: %s", leak, line)
			}
		}
		for _, key := range []string{"readsPerSecond", "MBps", "servedMBps", "inFlight", "mostInFlight", "grantWaitMs", "firstByteMs", "bodyMs",
			"decryptMs", "decompressMs", "protocols", "newConnections", "reusedConnections", "dials", "pipeBlockedSeconds"} {
			if _, ok := entry[key]; !ok {
				t.Fatalf("the summary lacks %s: %s", key, line)
			}
		}
		// an interval that only wrote the last chunks to the step, read in the one before, served bytes: not idle
		if entry["reads"].(float64) == 0 && entry["inFlight"].(float64) == 0 && entry["servedMBps"].(float64) == 0 &&
			entry["pipeBlockedSeconds"].(float64) == 0 {
			t.Fatalf("an idle interval was logged: %s", line)
		}
		if fb := entry["firstByteMs"].(map[string]any); entry["reads"].(float64) > 0 && fb["p50"].(float64) < 20 {
			t.Fatalf("the time to first byte is below the store's delay: %s", line)
		}
	}
	if reads != 64 {
		t.Fatalf("the summaries count %d of 64 reads:\n%s", reads, logged.String())
	}
}

// objectClient is the worker's client for object storage (ObjectClient) trusting the test server's certificate, with
// its transport otherwise as configured.
func objectClient(t *testing.T, srv *httptest.Server) *http.Client {
	t.Helper()
	c := ObjectClient()
	base, ok := c.Transport.(*http.Transport)
	if c.Transport == nil {
		base, ok = http.DefaultTransport.(*http.Transport)
	}
	if !ok {
		t.Fatalf("the object client's transport is a %T", c.Transport)
	}
	tr := base.Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, MinVersion: tls.VersionTLS12}
	c.Transport = tr
	return c
}

// A restore's reads ahead reach an object store as that many requests at the same moment through the worker's own
// client, over HTTP/2 and over HTTP/1.1: what connections they take is what the summary reports.
func TestARestoresReadsAheadAreConcurrentThroughTheWorkersClient(t *testing.T) {
	for _, protocol := range []string{"h2", "http/1.1"} {
		t.Run(protocol, func(t *testing.T) {
			const chunks = 4 * repository.ReadAheadChunks
			p := newReadPoint(t, chunks, 16<<10, 100*time.Millisecond, protocol)
			// the first ReadAheadChunks requests wait for each other: they reach the store together, or some wait in vain
			p.objs.gate = newBarrier(repository.ReadAheadChunks)
			stats := newReadStats(time.Now())
			p.serve(t, p.job(t, objectClient(t, p.objs.Server), nil), stats, io.Discard)
			sum := stats.take(time.Now())
			t.Logf("%s: at most %d requests at once; the server took %d connections, the reads dialed %d, %d reads took a new one "+
				"and %d a reused one; protocols %v", protocol, p.objs.most.Load(), p.objs.connections.Load(), sum.Dials,
				sum.NewConnections, sum.ReusedConnections, sum.Protocols)
			proto := map[string]string{"h2": "HTTP/2.0", "http/1.1": "HTTP/1.1"}[protocol]
			if sum.Protocols[proto] != chunks || sum.NewConnections == 0 || sum.Dials < sum.NewConnections {
				t.Fatalf("the summary %+v, the server took %d connections", sum, p.objs.connections.Load())
			}
			if missed := p.objs.gate.missed.Load(); missed != 0 {
				t.Fatalf("%d of the first %d requests waited in vain for the others: the reads ahead did not reach the store at once",
					missed, repository.ReadAheadChunks)
			}
		})
	}
}

// The summary shows the reads the windows of the streams being served allow in flight at its end: where a restore's
// adaptive read-ahead settled.
func TestAReadSummaryShowsTheStreamsWindows(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	s := newReadStats(start)
	first, endFirst := s.stream()
	second, endSecond := s.stream()
	first(32)
	first(36)
	second(24)
	if got := s.take(start.Add(time.Minute)).Window; got != 60 {
		t.Fatalf("two streams of 36 and 24 reads show a window of %d", got)
	}
	endFirst()
	if got := s.take(start.Add(2 * time.Minute)); got.Window != 24 || got.attrs()[len(got.attrs())-1] != 24 {
		t.Fatalf("the one stream left of 24 reads shows a window of %d", got.Window)
	}
	endSecond()
	if got := s.take(start.Add(3 * time.Minute)).Window; got != 0 {
		t.Fatalf("no stream shows a window of %d", got)
	}
}
