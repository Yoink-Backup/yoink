package repository

import (
	"testing"
	"time"
)

// rates is a simulated store's rate of reads at a window: rate(n) reads a second with n reads in flight.
type rates func(n int) float64

// run ends reads under l as store answers them, on l's clock, which advances by the time each read takes at the
// window in force, until reads ended, and answers the windows l took at each tenth of them.
func run(l *readLimit, at *time.Time, reads int, s rates) []int {
	var windows []int
	for i := range reads {
		*at = at.Add(time.Duration(float64(time.Second) / s(l.chunks())))
		l.ended()
		if (i+1)%(reads/10) == 0 {
			windows = append(windows, l.chunks())
		}
	}
	return windows
}

// testLimit is a readLimit of at most most reads on a fake clock.
func testLimit(most int) (*readLimit, *time.Time) {
	at := time.Unix(1_800_000_000, 0)
	l := newReadLimit(ReadAhead{Chunks: most, Bytes: 1 << 30}, nil)
	l.now = func() time.Time { return at }
	return l, &at
}

// shared is a link of bandwidth a second that all reads share, each waiting firstByte before its body: more than
// bandwidth times firstByte reads in flight only wait for their share.
func shared(bandwidth *float64, firstByte time.Duration) rates {
	return func(n int) float64 { return min(*bandwidth, float64(n)/firstByte.Seconds()) }
}

// Through a link the reads share, the window settles about where the link is full instead of at its ceiling.
func TestTheWindowSettlesWhereASharedLinkIsFull(t *testing.T) {
	l, at := testLimit(256)
	bandwidth := 400.0
	windows := run(l, at, 20000, shared(&bandwidth, 50*time.Millisecond)) // full at 20 reads
	t.Logf("windows: %v", windows)
	for _, n := range windows[5:] {
		if n < 16 || n > 40 {
			t.Fatalf("the window was at %d, not near the 20 reads that fill the link: %v", n, windows)
		}
	}
}

// From a store whose reads take as long however many run, the window grows to its ceiling.
func TestTheWindowGrowsToItsCeilingFromAStoreOfSteadyLatency(t *testing.T) {
	l, at := testLimit(256)
	windows := run(l, at, 20000, func(n int) float64 { return float64(n) / 0.2 })
	t.Logf("windows: %v", windows)
	if windows[len(windows)-1] != 256 {
		t.Fatalf("the window stopped at %d of its ceiling of 256: %v", windows[len(windows)-1], windows)
	}
}

// When the link slows down to a quarter, the window shrinks to about a quarter.
func TestTheWindowShrinksWhenTheSharedLinkSlowsDown(t *testing.T) {
	l, at := testLimit(256)
	bandwidth := 1600.0 // full at 80 reads
	before := run(l, at, 30000, shared(&bandwidth, 50*time.Millisecond))
	bandwidth = 400 // full at 20
	after := run(l, at, 30000, shared(&bandwidth, 50*time.Millisecond))
	t.Logf("windows before: %v, after: %v", before, after)
	if b, a := before[len(before)-1], after[len(after)-1]; b < 64 || a > 40 {
		t.Fatalf("the window went from %d to %d when the link's bandwidth fell to a quarter", b, a)
	}
}
