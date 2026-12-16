package worker

import (
	"context"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A restore's stream server measures its chunk reads and logs a summary of them once each ReadSummaryEvery while it
// reads (logReads): how many it read and at what rate, how many were in flight, how long each waited for its grant,
// for the store's first byte and for the rest of its body, how long its decryption and decompression took, which
// protocols and how many new and reused connections the reads took, how many connections they dialed, how long
// the stream waited on the step's pipe, and the reads its streams' windows allowed in flight at the window's end. The summary holds numbers and protocol names only: never a URL, an object's
// name or its data.

// DefaultReadSummaryEvery is how often a restore's stream server logs a summary of its chunk reads.
const DefaultReadSummaryEvery = time.Minute

// readSummaryMessage is the message of the summary's log line.
const readSummaryMessage = "a restore's chunk reads"

// maxSamples is how many of a window's times of each kind the summary keeps, a uniform sample of them all: every time
// of a few thousand reads a minute, in at most 32 KiB a kind.
const maxSamples = 4096

// partRead is what one chunk read measured: the wait for its grant, the store's time to its first byte and the rest
// of its body, its decryption, the protocol and whether its connection was reused, and its stored bytes.
type partRead struct {
	grantWait, firstByte, body, decrypt time.Duration
	proto                               string
	reused                              bool
	bytes                               int64
}

// trace times a read from start to its first byte, notes whether its connection was reused, and counts the
// connections the read dialed into s, including those another read took over or the transport closed unused.
func (s *readStats) trace(m *partRead, start time.Time) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn:              func(info httptrace.GotConnInfo) { m.reused = info.Reused },
		GotFirstResponseByte: func() { m.firstByte = time.Since(start) },
		ConnectDone: func(_, _ string, err error) {
			if err == nil {
				s.dialed()
			}
		},
	}
}

// samples keeps a uniform sample of at most maxSamples durations (reservoir sampling) of all it was given.
type samples struct {
	seen int
	kept []time.Duration
}

func (s *samples) add(d time.Duration) {
	s.seen++
	if len(s.kept) < maxSamples {
		s.kept = append(s.kept, d)
		return
	}
	if i := rand.IntN(s.seen); i < maxSamples {
		s.kept[i] = d
	}
}

// quantiles are a median and a 90th percentile.
type quantiles struct {
	P50, P90 time.Duration
}

// quantiles are the sample's median and 90th percentile, by the nearest rank.
func (s *samples) quantiles() quantiles {
	if len(s.kept) == 0 {
		return quantiles{}
	}
	sorted := slices.Sorted(slices.Values(s.kept))
	rank := func(q float64) time.Duration {
		return sorted[max(0, int(math.Ceil(q*float64(len(sorted))))-1)]
	}
	return quantiles{P50: rank(0.5), P90: rank(0.9)}
}

// readWindow is what a window of the summary gathered.
type readWindow struct {
	start                                       time.Time
	reads, newConnections, reusedConnections    int
	dials                                       int
	stored, served                              int64
	mostInFlight                                int
	grantWait, firstByte, body, decrypt, decomp samples
	protocols                                   map[string]int
	pipeBlocked                                 time.Duration
}

// readStats gathers a restore's chunk reads for the summary of each window, the reads in flight, and the read-ahead
// window of each stream being served (repository.Download.Window), by the stream's number.
type readStats struct {
	mu       sync.Mutex
	inFlight int
	w        readWindow
	windows  map[int]int
	streams  int
}

// newReadStats starts the first window at start.
func newReadStats(start time.Time) *readStats {
	return &readStats{w: readWindow{start: start, protocols: map[string]int{}}, windows: map[int]int{}}
}

// stream numbers a stream being served and answers the function that tells its read-ahead window and the one that
// ends it.
func (s *readStats) stream() (func(reads int), func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streams++
	n := s.streams
	return func(reads int) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.windows[n] = reads
		}, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.windows, n)
		}
}

// begin counts a read in flight: its request was sent.
func (s *readStats) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight++
	s.w.mostInFlight = max(s.w.mostInFlight, s.inFlight)
}

// end counts a read no longer in flight: its body was read, or it failed.
func (s *readStats) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight--
}

// read adds what a read measured.
func (s *readStats) read(m partRead) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.reads++
	s.w.stored += m.bytes
	s.w.grantWait.add(m.grantWait)
	s.w.firstByte.add(m.firstByte)
	s.w.body.add(m.body)
	s.w.decrypt.add(m.decrypt)
	s.w.protocols[m.proto]++
	if m.reused {
		s.w.reusedConnections++
	} else {
		s.w.newConnections++
	}
}

// dialed counts a connection dialed.
func (s *readStats) dialed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.dials++
}

// decompressed adds a chunk's decompression (repository.Download.Decompressed).
func (s *readStats) decompressed(took time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.decomp.add(took)
}

// wrote adds n bytes written to a step's pipe, which took blocked.
func (s *readStats) wrote(n int, blocked time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.served += int64(n)
	s.w.pipeBlocked += blocked
}

// readSummary is a window's summary.
type readSummary struct {
	Seconds                                  float64
	Reads                                    int
	ReadsPerSecond, MBps, ServedMBps         float64
	InFlight, MostInFlight                   int
	GrantWait, FirstByte, Body               quantiles
	Decrypt, Decompress                      quantiles
	Protocols                                map[string]int
	NewConnections, ReusedConnections, Dials int
	PipeBlocked                              time.Duration
	// Window is the reads the windows of the streams being served allowed in flight at the window's end.
	Window int
}

// take ends the window at now with its summary and starts the next, whose most reads in flight are those in flight.
func (s *readStats) take(now time.Time) readSummary {
	s.mu.Lock()
	w := s.w
	s.w = readWindow{start: now, protocols: map[string]int{}, mostInFlight: s.inFlight}
	inFlight := s.inFlight
	window := 0
	for _, n := range s.windows {
		window += n
	}
	s.mu.Unlock()
	seconds := now.Sub(w.start).Seconds()
	rate := func(n float64) float64 {
		if seconds <= 0 {
			return 0
		}
		return n / seconds
	}
	return readSummary{
		Seconds: seconds, Reads: w.reads, ReadsPerSecond: rate(float64(w.reads)),
		MBps: rate(float64(w.stored)) / 1e6, ServedMBps: rate(float64(w.served)) / 1e6,
		InFlight: inFlight, MostInFlight: w.mostInFlight,
		GrantWait: w.grantWait.quantiles(), FirstByte: w.firstByte.quantiles(), Body: w.body.quantiles(),
		Decrypt: w.decrypt.quantiles(), Decompress: w.decomp.quantiles(),
		Protocols: w.protocols, NewConnections: w.newConnections, ReusedConnections: w.reusedConnections, Dials: w.dials,
		PipeBlocked: w.pipeBlocked, Window: window,
	}
}

// idle says whether the window finished no read, ended with none in flight, served the steps nothing and waited on no
// pipe.
func (r readSummary) idle() bool {
	return r.Reads == 0 && r.InFlight == 0 && r.ServedMBps == 0 && r.PipeBlocked == 0
}

// attrs are the summary's log attributes: rates and sizes in two decimals, times in milliseconds.
func (r readSummary) attrs() []any {
	round := func(f float64) float64 { return math.Round(f*100) / 100 }
	ms := func(name string, q quantiles) slog.Attr {
		return slog.Group(name, "p50", round(q.P50.Seconds()*1e3), "p90", round(q.P90.Seconds()*1e3))
	}
	protocols := make([]string, 0, len(r.Protocols))
	for _, p := range slices.Sorted(maps.Keys(r.Protocols)) {
		protocols = append(protocols, p+"="+strconv.Itoa(r.Protocols[p]))
	}
	return []any{
		"seconds", round(r.Seconds), "reads", r.Reads, "readsPerSecond", round(r.ReadsPerSecond), "MBps", round(r.MBps),
		"servedMBps", round(r.ServedMBps), "inFlight", r.InFlight, "mostInFlight", r.MostInFlight,
		ms("grantWaitMs", r.GrantWait), ms("firstByteMs", r.FirstByte), ms("bodyMs", r.Body),
		ms("decryptMs", r.Decrypt), ms("decompressMs", r.Decompress),
		"protocols", strings.Join(protocols, ","), "newConnections", r.NewConnections, "reusedConnections", r.ReusedConnections,
		"dials", r.Dials,
		"pipeBlockedSeconds", round(r.PipeBlocked.Seconds()), "window", r.Window,
	}
}

// logReads logs the summary of stats each interval until ctx ends, and once more then, unless the window was idle.
func (j *Job) logReads(ctx context.Context, point string, stats *readStats, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			j.logReadSummary(point, stats.take(time.Now()))
			return
		case now := <-tick.C:
			j.logReadSummary(point, stats.take(now))
		}
	}
}

func (j *Job) logReadSummary(point string, r readSummary) {
	if r.idle() {
		return
	}
	j.Log.Info(readSummaryMessage, append([]any{"dataSet", j.DataSet, "point", point}, r.attrs()...)...)
}

// readSummaryEvery is how often the Job's restore stream server logs its summary.
func (j *Job) readSummaryEvery() time.Duration {
	if j.ReadSummaryEvery > 0 {
		return j.ReadSummaryEvery
	}
	return DefaultReadSummaryEvery
}

// pipeWriter writes a restore stream to a step's pipe and counts the bytes and the time each write took into stats: a
// write to a pipe whose buffer is full waits until the step reads.
type pipeWriter struct {
	w     io.Writer
	stats *readStats
}

func (p *pipeWriter) Write(b []byte) (int, error) {
	began := time.Now()
	n, err := p.w.Write(b)
	p.stats.wrote(n, time.Since(began))
	return n, err
}

// serve writes the whole of the download d of the index x to w, its chunks read through r, and counts the reads,
// their decompression and the writes into r's stats.
func (r *chunkReader) serve(ctx context.Context, w io.Writer, x *repository.ChunkIndex, d *repository.Download) (int64, error) {
	d.Decompressed = r.stats.decompressed
	d.ReadAhead = readAhead(RestoreServerParallel)
	window, end := r.stats.stream()
	defer end()
	d.Window = window
	return r.write(ctx, &pipeWriter{w: w, stats: r.stats}, x, d)
}
