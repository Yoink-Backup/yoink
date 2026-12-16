package repository

import (
	"sync"
	"time"
)

// A download keeps as many reads in flight as raise the rate its reads end at, and no more. It measures that rate
// over a round of its window's reads, after a round that lets a change settle, and probes. From a window it holds, it
// tries a larger one, twice as large until a climb first gains too little and a quarter larger after that, and keeps
// it while its rate gains at least two fifths of what it adds in reads, climbing on. A window that gains less goes
// back, and the download tries one a fifth smaller instead, which it keeps while its rate loses at most half of what
// it takes away, descending on. A store of a high latency, whose reads take as long however many run, so gets a
// window up to its ReadAhead, and a link the reads share, such as the streams of one HTTP/2 connection, one where it
// is about full: more reads would only wait longer for their share, hold their chunks longer and refill in bursts. A
// store that gets slower is probed again after a few rounds and gets a smaller window if that loses nothing. Read
// times alone cannot tell these apart: a store's reads vary by twice their least time without waiting behind others.
const (
	// minReadWindow and startReadWindow bound and begin a download's window, within its ReadAhead's chunks.
	minReadWindow   = 4
	startReadWindow = 32
	// measuredReads is the fewest reads a rate is measured over; holdRounds the measurements a window is held for
	// between probes
	measuredReads = 64
	holdRounds    = 2
	// climbGain is the least share of a larger window's added reads its rate must gain by; descentLoss the most share
	// of a smaller window's removed reads its rate may lose by
	climbGain   = 0.4
	descentLoss = 0.5
)

// probe is what a readLimit's current window is for.
type probe int

const (
	holding probe = iota
	climbing
	descending
)

// readLimit adapts a download's window between minReadWindow and its ReadAhead's chunks to the rate its reads end at.
type readLimit struct {
	mu   sync.Mutex
	most int
	tell func(int)
	// n is the window; held the window the probe began from, and rate the rate measured with it
	n, held int
	rate    float64
	probe   probe
	// started holds until the first climb that gains too little: until then, a climb doubles the window
	started bool
	left    int // the measurements to hold the window for
	// settle counts the reads to let end before measuring; counted the reads measured since began
	settle, counted int
	began           time.Time
	now             func() time.Time
}

// newReadLimit starts a window within the ReadAhead window, telling tell, when set, each window it takes.
func newReadLimit(window ReadAhead, tell func(int)) *readLimit {
	most := max(window.Chunks, 1)
	l := &readLimit{most: most, tell: tell, now: time.Now}
	l.set(min(startReadWindow, most), holding)
	return l
}

// chunks is how many reads the window holds.
func (l *readLimit) chunks() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

// set takes window n for purpose, to be measured once the reads begun under the last one ended, under mu.
func (l *readLimit) set(n int, purpose probe) {
	changed := n != l.n
	l.n, l.probe = n, purpose
	l.settle, l.counted = 0, 0
	if changed {
		l.settle = n
		if l.tell != nil {
			l.tell(n)
		}
	}
}

func (l *readLimit) larger(n int) int {
	if !l.started {
		return min(l.most, 2*n)
	}
	return min(l.most, max(n+1, n*5/4))
}
func (l *readLimit) smaller(n int) int { return max(min(minReadWindow, l.most), min(n-1, n*4/5)) }

// ended counts a read that ended and, once a measurement is complete, decides the next window.
func (l *readLimit) ended() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.settle > 0 {
		l.settle--
		return
	}
	if l.counted == 0 {
		l.began = l.now()
		l.counted = 1
		return
	}
	if l.counted++; l.counted <= max(l.n, measuredReads) {
		return
	}
	elapsed := l.now().Sub(l.began)
	if elapsed <= 0 {
		l.counted = 0
		return
	}
	l.decide(float64(l.counted-1) / elapsed.Seconds())
}

// decide takes the next window after measuring rate with the current one, under mu.
func (l *readLimit) decide(rate float64) {
	switch l.probe {
	case climbing:
		if rate >= l.rate*(1+climbGain*(float64(l.n)/float64(l.held)-1)) {
			l.held, l.rate = l.n, rate
			if next := l.larger(l.n); next != l.n {
				l.set(next, climbing)
				return
			}
			l.left = holdRounds
			l.set(l.n, holding)
			return
		}
		// no faster: back, and try smaller
		l.started = true
		if next := l.smaller(l.held); next != l.held {
			l.set(next, descending)
			return
		}
		l.left = holdRounds
		l.set(l.held, holding)
	case descending:
		if rate >= l.rate*(1-descentLoss*(1-float64(l.n)/float64(l.held))) {
			l.held, l.rate = l.n, rate
			if next := l.smaller(l.n); next != l.n {
				l.set(next, descending)
				return
			}
			l.left = holdRounds
			l.set(l.n, holding)
			return
		}
		l.left = holdRounds
		l.set(l.held, holding)
	default:
		l.held, l.rate = l.n, rate
		if l.left--; l.left > 0 {
			l.set(l.n, holding)
			return
		}
		if next := l.larger(l.n); next != l.n {
			l.set(next, climbing)
			return
		}
		if next := l.smaller(l.n); next != l.n {
			l.set(next, descending)
			return
		}
		l.left = holdRounds
		l.set(l.n, holding)
	}
}
