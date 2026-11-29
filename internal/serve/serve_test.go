package serve_test

import (
	"context"
	"io"
	"net"
	"net/http"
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
		_ = serve.Serve(ctx, &http.Server{Handler: handler}, ln, 5*time.Second)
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
