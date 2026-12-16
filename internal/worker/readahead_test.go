package worker

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A restore's downloads read ahead as far as the process's memory limit allows (repository.ReadAheadFor): a stream
// server of a 2Gi worker hides a store's latency behind more reads than one of 512Mi.
func TestARestoresWindowFollowsTheMemoryLimit(t *testing.T) {
	before := debug.SetMemoryLimit(2 << 30 * 9 / 10)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	if got, want := readAhead(RestoreServerParallel), repository.ReadAheadFor(2<<30*9/10, RestoreServerParallel); got != want || got.Chunks <= repository.ReadAheadChunks {
		t.Fatalf("a 2Gi worker reads ahead %+v, want %+v", got, want)
	}
	debug.SetMemoryLimit(int64(^uint64(0) >> 1))
	if got := readAhead(RestoreServerParallel); got != repository.ReadAheadFor(0, RestoreServerParallel) {
		t.Fatalf("a process without a memory limit reads ahead %+v", got)
	}
}

// The object client keeps a connection of every read in flight for the next: a store that answers over HTTP/1.1 is
// read over as many connections as reads run at once, each opened once, not once per read.
func TestTheObjectClientKeepsAConnectionPerReadInFlight(t *testing.T) {
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(make([]byte, 1<<10))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c := ObjectClient()
	const parallel, rounds = 64, 5
	for range rounds {
		var wg sync.WaitGroup
		for range parallel {
			wg.Go(func() {
				resp, err := c.Get(srv.URL)
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			})
		}
		wg.Wait()
	}
	// a connection goes back to the pool after its body was read, so a read of the next round may dial before the
	// connection of one of the last is back; with two kept per host, most of the 320 reads dial
	if n := opened.Load(); n > 2*parallel {
		t.Fatalf("%d reads in %d rounds of %d opened %d connections, more than %d", parallel*rounds, rounds, parallel, n, 2*parallel)
	}
}
