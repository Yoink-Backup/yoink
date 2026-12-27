package s3

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// An object read slower than its store sends it waits in the store, not in memory: the copier streams many at once from
// a near store into a distant one, and what the client takes in ahead of its reader adds up over all of them.
func TestASlowReaderHoldsBackItsStore(t *testing.T) {
	const size = 16 << 20
	var sent atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("read over %s, not HTTP/2", r.Proto)
		}
		piece := make([]byte, 64<<10)
		for sent.Load() < size {
			n, err := w.Write(piece)
			if err != nil {
				return
			}
			sent.Add(int64(n))
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	own := transport.Clone()
	own.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer own.CloseIdleConnections()
	c := New("region-a", func(string) string { return srv.URL }, store.Credentials{AccessKey: "a", SecretKey: "s"})
	c.HTTP = &http.Client{Transport: own}
	body, _, _, err := c.OpenChecksum(t.Context(), "bucket", "key")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	// nothing reads: the store sends until the client's window is full
	for before := int64(-1); before != sent.Load(); {
		before = sent.Load()
		time.Sleep(200 * time.Millisecond)
	}
	// the server's own write buffer and the socket's come on top of the window
	if got := sent.Load(); got > 2*StreamBuffer {
		t.Fatalf("the store sent %d KiB ahead of the reader", got>>10)
	}
}
