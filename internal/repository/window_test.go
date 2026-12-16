package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// smallFile is a file of n chunks of 1 KiB each, stored uncompressed, and its chunks' bytes by ID: a download of many
// chunks whose reads cost no CPU worth measuring.
func smallFile(n int) (*ChunkIndex, map[string][]byte) {
	x := &ChunkIndex{Chunker: ChunkerName}
	stored := map[string][]byte{}
	whole := sha256.New()
	f := ChunkedFile{Path: "dump"}
	for i := range n {
		data := randomBytes(uint64(i+1), 1<<10)
		sum := sha256.Sum256(data)
		id := fmt.Sprintf("%032x", i)
		x.Chunks = append(x.Chunks, Chunk{SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data)), Compression: CompressionNone,
			StoredSize: int64(len(data)), ID: id})
		stored[id] = data
		f.Chunks = append(f.Chunks, i)
		f.Size += int64(len(data))
		whole.Write(data)
	}
	f.Digest = fmt.Sprintf("sha256:%x", whole.Sum(nil))
	x.Files = []ChunkedFile{f}
	return x, stored
}

// link is a store behind a link of a bandwidth all reads in their body share equally, as the streams of one HTTP/2
// connection do: a read waits about firstByte, from half to one and a half times it as a store's first bytes vary, then
// for its share of the link until its chunk came through. Its bandwidth
// in chunks a second may change while it runs. The link is simulated exactly, in the time between the bodies' ends.
type link struct {
	firstByte time.Duration
	stored    map[string][]byte
	arrive    chan chan struct{}
	rate      chan float64
	reading   atomic.Int32
	stop      chan struct{}
}

func newLink(firstByte time.Duration, perSecond float64, stored map[string][]byte) *link {
	l := &link{firstByte: firstByte, stored: stored, arrive: make(chan chan struct{}), rate: make(chan float64), stop: make(chan struct{})}
	go func() {
		bodies := map[chan struct{}]float64{} // each body's chunk still to come, of 1
		last := time.Now()
		timer := time.NewTimer(time.Hour)
		defer timer.Stop()
		for {
			// every body got its share of the time since the last event
			now := time.Now()
			if n := len(bodies); n > 0 && perSecond > 0 {
				share := perSecond * now.Sub(last).Seconds() / float64(n)
				for done, left := range bodies {
					if left -= share; left <= 1e-9 {
						close(done)
						delete(bodies, done)
						continue
					}
					bodies[done] = left
				}
			}
			last = now
			wait := time.Hour
			if n := len(bodies); n > 0 && perSecond > 0 {
				least := 1.0
				for _, left := range bodies {
					least = min(least, left)
				}
				wait = time.Duration(least * float64(n) / perSecond * float64(time.Second))
			}
			timer.Reset(wait)
			select {
			case <-l.stop:
				return
			case done := <-l.arrive:
				bodies[done] = 1
			case perSecond = <-l.rate:
			case <-timer.C:
			}
		}
	}()
	return l
}

func (l *link) close() { close(l.stop) }

func (l *link) setPerSecond(perSecond float64) { l.rate <- perSecond }

func (l *link) read(ctx context.Context, x *ChunkIndex, i int) ([]byte, error) {
	l.reading.Add(1)
	defer l.reading.Add(-1)
	time.Sleep(l.firstByte/2 + rand.N(l.firstByte))
	done := make(chan struct{})
	select {
	case l.arrive <- done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return l.stored[x.Chunks[i].ID], nil
}

// windowLog records a download's window as it changes and, every few milliseconds, the window and the reads in flight
// beside it.
type windowLog struct {
	mu      sync.Mutex
	windows []int
	// busy holds, of each sample, the reads in flight as a share of the window at that time; sampled the window
	busy    []float64
	sampled []windowSample
}

// windowSample is the window at a time.
type windowSample struct {
	at     time.Time
	window int
}

// mean is the window's mean over the samples from from to to.
func (w *windowLog) mean(from, to time.Time) float64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	var sum, n float64
	for _, s := range w.sampled {
		if !s.at.Before(from) && s.at.Before(to) {
			sum += float64(s.window)
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / n
}

func (w *windowLog) set(n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.windows = append(w.windows, n)
}

func (w *windowLog) last() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.windows) == 0 {
		return 0
	}
	return w.windows[len(w.windows)-1]
}

// sample samples l's reads in flight against the window every 5 ms until stop closes.
func (w *windowLog) sample(l *link, stop chan struct{}) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			if n := w.last(); n > 0 {
				w.mu.Lock()
				w.busy = append(w.busy, float64(l.reading.Load())/float64(n))
				w.sampled = append(w.sampled, windowSample{time.Now(), n})
				w.mu.Unlock()
			}
		}
	}
}

// download reads the file through l with a window of at most most chunks and answers the chunks read a second.
func download(t *testing.T, x *ChunkIndex, l *link, most int, w *windowLog) float64 {
	t.Helper()
	d, err := FileDownload(x, "dump")
	if err != nil {
		t.Fatal(err)
	}
	d.ReadAhead = ReadAhead{Chunks: most, Bytes: 1 << 30}
	d.Window = w.set
	stop := make(chan struct{})
	go w.sample(l, stop)
	defer close(stop)
	start := time.Now()
	if _, err := d.WriteRange(context.Background(), io.Discard, x, l.read, 0, d.Size); err != nil {
		t.Fatal(err)
	}
	return float64(len(x.Chunks)) / time.Since(start).Seconds()
}

func skipTimed(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("streams for seconds through a simulated store")
	}
	if raceDetector {
		t.Skip("the race detector slows the simulated store's clock")
	}
}

// Through a link that all reads share, as the streams of one HTTP/2 connection do, more reads in flight than the link's
// bandwidth times a read's latency only wait longer for their share: the window settles near that product instead of
// at its ceiling, the download still streams at about the link's bandwidth, and a read starts whenever another ended,
// so the reads in flight stay near the window instead of falling to none between bursts.
func TestTheWindowSettlesAtWhatASharedLinkCarries(t *testing.T) {
	skipTimed(t)
	x, stored := smallFile(3000)
	l := newLink(40*time.Millisecond, 400, stored) // carries 16 reads of 40 ms at once
	defer l.close()
	var w windowLog
	rate := download(t, x, l, 256, &w)
	settled := w.last()
	t.Logf("%.0f chunks/s, window settled at %d, %d changes", rate, settled, len(w.windows))
	if settled > 64 || settled < 12 {
		t.Errorf("the window settled at %d, not near the link's 16", settled)
	}
	// the simulated link carries 280 chunks/s with 32 reads in flight and 360 with 64, at three times the read time
	if rate < 0.7*400 {
		t.Errorf("%.0f chunks/s through a link of 400", rate)
	}
	w.mu.Lock()
	busy := slices.Sorted(slices.Values(w.busy[len(w.busy)/4:]))
	w.mu.Unlock()
	if p10 := busy[len(busy)/10]; p10 < 0.5 {
		t.Errorf("a tenth of the time fewer than %.0f %% of the window's reads were in flight: the window refills in bursts", p10*100)
	}
}

// From a store of a high but steady latency, the window grows to its ceiling: more reads in flight carry more.
func TestTheWindowGrowsToItsCeilingWhileLatencyStaysFlat(t *testing.T) {
	skipTimed(t)
	x, stored := smallFile(4000)
	l := newLink(100*time.Millisecond, 1e6, stored) // a link that carries any window: each read takes 100 ms
	defer l.close()
	var w windowLog
	rate := download(t, x, l, 128, &w)
	t.Logf("%.0f chunks/s, window at %d", rate, w.last())
	if w.last() != 128 {
		t.Errorf("the window stopped at %d of its ceiling of 128", w.last())
	}
	if rate < 700 {
		t.Errorf("%.0f chunks/s from a store of 100 ms with 128 reads in flight", rate)
	}
}

// When the link slows down in the middle of a download, the window shrinks to what it now carries.
func TestTheWindowShrinksWhenTheLinkSlowsDown(t *testing.T) {
	skipTimed(t)
	x, stored := smallFile(4000)
	l := newLink(40*time.Millisecond, 800, stored) // 32 reads of 40 ms
	defer l.close()
	var w windowLog
	start := time.Now()
	slowed := start.Add(2500 * time.Millisecond)
	go func() {
		time.Sleep(time.Until(slowed))
		l.setPerSecond(200) // 8 reads of 40 ms
	}()
	download(t, x, l, 256, &w)
	end := time.Now()
	before, after := w.mean(start.Add(time.Second), slowed), w.mean(slowed.Add(end.Sub(slowed)/2), end)
	t.Logf("a window of %.1f on average before the link slowed down, %.1f at the end, after %v: %v", before, after,
		end.Sub(slowed).Round(time.Second), w.windows)
	if before == 0 || after > 0.6*before {
		t.Errorf("the window went from %.1f to %.1f on average when the link's bandwidth fell to a quarter", before, after)
	}
}
