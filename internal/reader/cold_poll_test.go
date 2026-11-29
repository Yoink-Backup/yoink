package reader_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// inFlight wraps every client of the reader's locations and holds each HEAD at a barrier until enough of them run at
// once: at least barrierHeads, among them one of each region (bucket prefix a- for region-a, b- for region-b). Requests
// that may overlap therefore do, however slowly the machine runs them; a reader that sends them one after the other
// never reaches the barrier, which gives way after barrierWait so the test fails instead of hanging.
type inFlight struct {
	mu        sync.Mutex
	now, most int
	region    map[string]int // bucket prefix => HEADs running now
	reached   chan struct{}  // closed once the barrier gives way
	timedOut  bool           // it gave way because barrierWait passed
	once      sync.Once
}

const (
	barrierHeads = 8
	barrierWait  = 30 * time.Second
)

func (f *inFlight) open(timedOut bool) {
	f.once.Do(func() {
		f.timedOut = timedOut
		close(f.reached)
	})
}

func watchHeads(t *testing.T, r *reader.Reader) *inFlight {
	t.Helper()
	f := &inFlight{region: map[string]int{}, reached: make(chan struct{})}
	for _, l := range r.Locations {
		for _, target := range l.Targets {
			client := *target.Client.(*s3.Bucket).Client.HTTP
			next := client.Transport
			if next == nil {
				next = http.DefaultTransport
			}
			client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodHead {
					return next.RoundTrip(req)
				}
				prefix := strings.TrimPrefix(req.URL.Path, "/")[:2]
				f.mu.Lock()
				f.now++
				f.region[prefix]++
				f.most = max(f.most, f.now)
				if f.now >= barrierHeads && f.region["a-"] > 0 && f.region["b-"] > 0 {
					f.open(false)
				}
				f.mu.Unlock()
				defer func() {
					f.mu.Lock()
					f.now--
					f.region[prefix]--
					f.mu.Unlock()
				}()
				select {
				case <-f.reached:
				case <-time.After(barrierWait):
					f.mu.Lock()
					f.open(true)
					f.mu.Unlock()
				}
				return next.RoundTrip(req)
			})
			target.Client.(*s3.Bucket).Client.HTTP = &client
		}
	}
	return f
}

// After a restart the reader knows no object's lock yet and reads every one: it reads them side by side, a bounded
// number at a time, and the locations at the same time, so the first poll of a large repository takes about as long as
// a later one instead of one request after the other for each object. What it serves stays exactly what a poll of one
// request at a time serves.
func TestTheFirstPollReadsTheLocksSideBySide(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Now().UTC().Truncate(time.Second)
	short := &s3test.Object{LockMode: "COMPLIANCE", LockUntil: written.Add(time.Hour)}
	for _, b := range []string{"a-r30", "b-r30"} {
		for i := range 64 {
			var lock *s3test.Object
			if i%8 == 0 {
				lock = short
			}
			srv.Store(b, fmt.Sprintf("%sdata/%05d.age", dir, i), []byte("age"), written, lock)
		}
		srv.Store(b, dir+"manifest.json", manifest(t), written, nil)
	}
	f := watchHeads(t, r)
	r.Poll(t.Context())
	if f.timedOut {
		t.Errorf("at most %d HEADs ran at once, want %d with both locations among them", f.most, barrierHeads)
	}
	if f.most > 2*reader.LockReads {
		t.Errorf("%d HEADs ran at once, want at most %d", f.most, 2*reader.LockReads)
	}
	out := series(reg)
	for _, loc := range []string{"region-a", "region-b"} {
		for _, want := range []string{
			`yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="shorter",location="` + loc + `"} 8`,
			`yoink_object_lock_wrong{dataset="web-app/web-app-postgresql",kind="mode",location="` + loc + `"} 0`,
			`yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="` + loc + `"} ` + itoa(written.Unix()),
			`yoink_reader_up{location="` + loc + `"} 1`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("no %s in\n%s", want, out)
			}
		}
	}
	// a later poll reads no lock again
	before := srv.Count(http.MethodHead)
	r.Poll(t.Context())
	if heads := srv.Count(http.MethodHead) - before; heads != 0 {
		t.Errorf("%d HEADs in the second poll", heads)
	}
}
