package s3_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Requests side by side to one store keep their connections: the age reader reads many object locks at once, and a
// connection closed after each request would cost a new connection, and with TLS a new handshake, per object. The
// clients share their connections, since a caller makes a new client for each store and each round.
func TestParallelRequestsKeepTheirConnections(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	const parallel = 16
	for range 3 {
		c := s3.New("region-a", func(bucket string) string { return srv.URL + "/" + bucket }, store.Credentials{AccessKey: "a", SecretKey: "s"})
		var wg sync.WaitGroup
		for range parallel {
			wg.Go(func() {
				if _, err := c.Head(t.Context(), "bucket", "key"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	if n := opened.Load(); n > parallel {
		t.Fatalf("%d connections for %d requests at a time", n, parallel)
	}
}
