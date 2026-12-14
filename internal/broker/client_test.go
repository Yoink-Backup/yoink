package broker_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func tokenFile(t *testing.T) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(f, []byte("worker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// answer serves path on ln, answering each request with the status first answers, then 200 with {"ok":true}.
func answer(t *testing.T, ln net.Listener, first []int, calls *atomic.Int32) {
	t.Helper()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer worker" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		n := int(calls.Add(1))
		if n <= len(first) {
			http.Error(w, "not now", first[n-1])
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// A broker that is restarting, as in a rollout, refuses connections for a moment: a call waits for it instead of
// failing the run, and its error names the broker, not object storage, when it never comes back.
func TestACallWaitsForABrokerThatRefusesConnectionsForAMoment(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close() // nothing listens: every dial is refused until the broker is back
	var calls atomic.Int32
	go func() {
		time.Sleep(300 * time.Millisecond)
		back, err := net.Listen("tcp", addr)
		if err != nil {
			t.Error(err)
			return
		}
		answer(t, back, nil, &calls)
	}()
	c := &broker.Client{URL: "http://" + addr, TokenFile: tokenFile(t), HTTP: &http.Client{}, RetryFor: 10 * time.Second}
	var out struct{ OK bool }
	if err := c.Post(context.Background(), "/v1/upload", map[string]string{}, &out, 1<<20); err != nil {
		t.Fatalf("a call to a broker that is back after a moment: %v", err)
	}
	if !out.OK || calls.Load() != 1 {
		t.Fatalf("answer %v after %d calls", out, calls.Load())
	}

	gone, _ := net.Listen("tcp", "127.0.0.1:0")
	goneAddr := gone.Addr().String()
	_ = gone.Close()
	c = &broker.Client{URL: "http://" + goneAddr, TokenFile: tokenFile(t), HTTP: &http.Client{}, RetryFor: 500 * time.Millisecond}
	err = c.Post(context.Background(), "/v1/upload", map[string]string{}, &out, 1<<20)
	if err == nil {
		t.Fatal("a broker that never comes back fails the call")
	}
	if msg := store.Keyless(err).Error(); !strings.HasPrefix(msg, "the broker: ") || strings.Contains(msg, "object storage") {
		t.Fatalf("the error names the broker: %q", msg)
	}
}

// A broker that answers 503 is stopping or not ready yet: the call tries again; any other refusal is the answer.
func TestACallTriesAgainOnlyWhileTheBrokerIsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first []int
		calls int32
		fails bool
	}{
		{"unavailable twice", []int{http.StatusServiceUnavailable, http.StatusServiceUnavailable}, 3, false},
		{"forbidden", []int{http.StatusForbidden}, 1, true},
		{"not found", []int{http.StatusNotFound}, 1, true},
		{"failed", []int{http.StatusInternalServerError}, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			answer(t, ln, tc.first, &calls)
			c := &broker.Client{URL: "http://" + ln.Addr().String(), TokenFile: tokenFile(t), HTTP: &http.Client{}, RetryFor: 10 * time.Second}
			var out struct{ OK bool }
			err = c.Post(context.Background(), "/v1/read", map[string]string{}, &out, 1<<20)
			if (err != nil) != tc.fails || calls.Load() != tc.calls {
				t.Fatalf("error %v after %d calls, want %d calls", err, calls.Load(), tc.calls)
			}
			if tc.fails && !strings.Contains(err.Error(), "the broker refused /v1/read: ") {
				t.Fatalf("a refusal names the path and status: %v", err)
			}
		})
	}
}

// The run's context ends the waiting at once.
func TestACallStopsWaitingWhenItsContextEnds(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	c := &broker.Client{URL: "http://" + addr, TokenFile: tokenFile(t), HTTP: &http.Client{}, RetryFor: time.Hour}
	start := time.Now()
	err := c.Post(ctx, "/v1/begin", map[string]string{}, &struct{}{}, 1<<20)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("error %v after %s", err, time.Since(start))
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the context's end is the error: %v", err)
	}
}

// hangFirst serves on ln: its first request gets no answer until the client gives it up, as one on a connection to a
// broker Pod that a rollout removed does, and each later one 200 with {"ok":true}.
func hangFirst(t *testing.T, ln net.Listener, calls *atomic.Int32) {
	t.Helper()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// A request that only reads or grants, which repeating changes nothing, is sent again when the broker gives no answer
// within the client's timeout, as one to a broker Pod a rollout removed: a restore that asks for read grants then goes
// on. A request that is not to be repeated, such as a run's begin, fails instead.
func TestARepeatableCallIsSentAgainWhenTheBrokerGivesNoAnswer(t *testing.T) {
	for path, repeat := range map[string]bool{"/v1/objects": true, "/v1/read": true, "/v1/uploads": true, "/v1/begin": false} {
		t.Run(strings.TrimPrefix(path, "/v1/"), func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			hangFirst(t, ln, &calls)
			c := &broker.Client{URL: "http://" + ln.Addr().String(), TokenFile: tokenFile(t), HTTP: &http.Client{Timeout: 200 * time.Millisecond},
				RetryFor: 5 * time.Second}
			var out struct{ OK bool }
			err = c.Post(t.Context(), path, map[string]string{}, &out, 1<<10)
			switch {
			case repeat && (err != nil || !out.OK || calls.Load() != 2):
				t.Fatalf("a repeatable call without an answer: %v %+v after %d calls", err, out, calls.Load())
			case !repeat && (err == nil || calls.Load() != 1):
				t.Fatalf("a call not to be repeated was sent %d times: %v", calls.Load(), err)
			}
		})
	}
}
