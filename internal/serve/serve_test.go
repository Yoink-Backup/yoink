package serve_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/serve"
)

// A request in flight when the process is told to stop gets its answer, and Serve returns only after it.
func TestServeLetsARequestInFlightFinish(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("granted"))
	})
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan time.Time, 1)
	go func() {
		_ = serve.Serve(ctx, &http.Server{Handler: handler}, ln, 0, 5*time.Second)
		returned <- time.Now()
	}()
	answer := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err != nil {
			answer <- err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		answer <- string(b)
	}()
	<-started
	cancel()
	if got := <-answer; got != "granted" {
		t.Fatalf("the request in flight got %q", got)
	}
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after draining")
	}
}

// A stopping server keeps taking new connections for its delay, while its Service still sends it some, and answers its
// readiness probe 503 so the endpoints drop it; only then does it stop listening and drain.
func TestServeKeepsTakingRequestsForItsDelayButIsNoLongerReady(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /grant", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("granted")) })
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})
	go func() {
		_ = serve.Serve(ctx, &http.Server{Handler: mux}, ln, 600*time.Millisecond, 5*time.Second)
		close(returned)
	}()
	get := func(path string) (int, string) {
		// a new connection each time, as a client the Service sends here
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get("http://" + ln.Addr().String() + path)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Fatalf("a running server is ready: %d", code)
	}
	cancel()
	time.Sleep(100 * time.Millisecond)
	if code, body := get("/grant"); code != http.StatusOK || body != "granted" {
		t.Fatalf("a stopping server still answers a new connection within its delay: %d %q", code, body)
	}
	if code, _ := get("/healthz"); code != http.StatusServiceUnavailable {
		t.Fatalf("a stopping server is not ready: %d", code)
	}
	select {
	case <-returned:
		t.Fatal("Serve returned before its delay")
	default:
	}
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its delay and drain")
	}
	if code, _ := get("/grant"); code != 0 {
		t.Fatalf("a stopped server takes no connection: %d", code)
	}
}
