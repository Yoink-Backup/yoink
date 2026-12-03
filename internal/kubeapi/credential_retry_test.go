package kubeapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A scriptable clock and plugin exercise the production cache and transport without real expiry or process scheduling.
type retryCredential struct {
	c     credential
	now   time.Time
	run   func(context.Context) (string, time.Time, error)
	pause func(context.Context, time.Duration) error
}

func (r *retryCredential) current(ctx context.Context, refused string) (string, time.Time, error) {
	return r.c.currentWith(ctx, refused, func() time.Time { return r.now }, r.run, r.pause)
}

func newRetryCredential() *retryCredential {
	r := &retryCredential{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	r.pause = func(ctx context.Context, d time.Duration) error {
		r.now = r.now.Add(d)
		return ctx.Err()
	}
	return r
}

type retryTransportFunc func(*http.Request) (*http.Response, error)

func (f retryTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type retryResponseBody struct {
	io.Reader
	closed bool
}

func (b *retryResponseBody) Close() error { b.closed = true; return nil }

func TestBearerRetriesSuccessiveRenewals(t *testing.T) {
	r := newRetryCredential()
	var calls []time.Time
	r.run = func(context.Context) (string, time.Time, error) {
		calls = append(calls, r.now)
		return fmt.Sprintf("token-%d", len(calls)), r.now.Add(time.Hour), nil
	}
	var bodies []*retryResponseBody
	b := bearer{c: r, next: retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		want := fmt.Sprintf("Bearer token-%d", len(bodies)+1)
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("authorization = %q, want %q", got, want)
		}
		data, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil || string(data) != "payload" || req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request was not replayed intact: %v", err)
		}
		body := &retryResponseBody{Reader: strings.NewReader("response")}
		bodies = append(bodies, body)
		status := http.StatusUnauthorized
		if len(bodies) == 3 {
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Body: body}, nil
	})}
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK || len(bodies) != 3 || len(calls) != 3 {
		t.Fatalf("successive renewals: response %v, error %v, requests %d, plugin calls %d", resp, err, len(bodies), len(calls))
	}
	if calls[2].Sub(calls[1]) < forcedInterval {
		t.Fatal("forced refreshes were not throttled")
	}
	if !bodies[0].closed || !bodies[1].closed || bodies[2].closed {
		t.Fatal("only discarded response bodies should be closed")
	}
	if req.Header.Get("Authorization") != "" {
		t.Fatal("original request was modified")
	}
	_ = resp.Body.Close()
}

func TestBearerStopsWithoutProgress(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tokens     []string
		status     int
		stream     bool
		want       int
		wantPlugin int
	}{
		{"same token", []string{"a", "a"}, 401, false, 1, 2},
		{"token cycle", []string{"a", "b", "a"}, 401, false, 2, 3},
		{"retry bound", []string{"a", "b", "c", "d"}, 401, false, 4, 4},
		{"forbidden", []string{"a"}, 403, false, 1, 1},
		{"streaming body", []string{"a"}, 401, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRetryCredential()
			calls := 0
			r.run = func(context.Context) (string, time.Time, error) {
				if calls >= len(tc.tokens) {
					t.Fatal("unexpected plugin call")
				}
				token := tc.tokens[calls]
				calls++
				return token, r.now.Add(time.Hour), nil
			}
			var bodies []*retryResponseBody
			b := bearer{c: r, next: retryTransportFunc(func(req *http.Request) (*http.Response, error) {
				if req.Body != nil {
					_ = req.Body.Close()
				}
				body := &retryResponseBody{Reader: strings.NewReader("original error")}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: tc.status, Body: body}, nil
			})}
			var input io.Reader
			if tc.stream {
				input = io.NopCloser(strings.NewReader("stream")) // NewRequest cannot replay it
			}
			req, err := http.NewRequest(http.MethodGet, "https://example.invalid", input)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := b.RoundTrip(req)
			if err != nil || resp.StatusCode != tc.status || len(bodies) != tc.want || calls != tc.wantPlugin {
				t.Fatalf("response %v, error %v, requests %d, plugin calls %d", resp, err, len(bodies), calls)
			}
			for i, body := range bodies {
				if body.closed != (i < len(bodies)-1) {
					t.Fatalf("response %d closed = %v", i, body.closed)
				}
			}
			data, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || string(data) != "original error" {
				t.Fatal("the final 401/403 response was lost")
			}
		})
	}
}

func TestBearerCancelsDuringCooldown(t *testing.T) {
	r := newRetryCredential()
	calls := 0
	r.run = func(context.Context) (string, time.Time, error) {
		calls++
		return fmt.Sprintf("token-%d", calls), r.now.Add(time.Hour), nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.pause = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	var bodies []*retryResponseBody
	b := bearer{c: r, next: retryTransportFunc(func(*http.Request) (*http.Response, error) {
		body := &retryResponseBody{Reader: strings.NewReader("unauthorized")}
		bodies = append(bodies, body)
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: body}, nil
	})}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := b.RoundTrip(req)
	if resp != nil || !errors.Is(err, context.Canceled) || calls != 2 || len(bodies) != 2 || !bodies[0].closed || !bodies[1].closed {
		t.Fatalf("cancellation: response %v, error %v, calls %d, requests %d", resp, err, calls, len(bodies))
	}
}

func TestCurrentRechecksExpiryAfterPlugin(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		want string
	}{
		{"failure after expiry", "failure", ""},
		{"plugin returns expired replacement", "expired", ""},
		{"plugin returns same expired token", "same expired", ""},
		{"plugin extends same token", "extended", "old"},
		{"plugin returns non-expiring token", "permanent", "new"},
		{"failure before expiry", "still valid", "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRetryCredential()
			r.c.token, r.c.expiry, r.c.refreshAt = "old", r.now.Add(time.Second), r.now
			r.run = func(context.Context) (string, time.Time, error) {
				if tc.mode == "still valid" {
					r.now = r.now.Add(500 * time.Millisecond)
					return "", time.Time{}, errors.New("plugin failed")
				}
				r.now = r.now.Add(2 * time.Second)
				switch tc.mode {
				case "failure":
					return "", time.Time{}, errors.New("plugin failed")
				case "expired":
					return "new", r.now, nil
				case "same expired":
					return "old", r.now.Add(-time.Second), nil
				case "extended":
					return "old", r.now.Add(time.Hour), nil
				case "permanent":
					return "new", time.Time{}, nil
				default:
					t.Fatal("unexpected mode")
					return "", time.Time{}, nil
				}
			}
			token, expiry, err := r.current(context.Background(), "")
			if token != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("token %q, expiry %v, error %v", token, expiry, err)
			}
			if tc.want != "" && !expiry.IsZero() && !r.now.Before(expiry) {
				t.Fatal("returned an expired token")
			}
			if tc.mode == "extended" && (!r.c.expiry.Equal(r.now.Add(time.Hour)) || !r.c.refreshAt.After(r.now)) {
				t.Fatal("the cache did not record the extended expiry")
			}
			if tc.mode == "permanent" && !r.c.refreshAt.IsZero() {
				t.Fatal("a non-expiring token retained the old refresh deadline")
			}
			if tc.mode == "still valid" && !r.c.retryAt.Equal(r.now.Add(retryEvery)) {
				t.Fatal("the retry deadline was calculated before the plugin finished")
			}
		})
	}
}

func TestCurrentDoesNotReuseExpiredReplacement(t *testing.T) {
	r := newRetryCredential()
	r.c.token, r.c.expiry = "already replaced", r.now
	// The previous forced refresh was recent. An expired replacement must still not be sent.
	r.c.forcedAt, r.c.forcedToken = r.now, "old"
	r.run = func(context.Context) (string, time.Time, error) {
		return "fresh", r.now.Add(time.Hour), nil
	}
	token, _, err := r.current(context.Background(), "old")
	if err != nil || token != "fresh" {
		t.Fatalf("expired replacement returned: %q, %v", token, err)
	}
}

func TestCurrentRechecksSharedCacheAfterCooldown(t *testing.T) {
	r := newRetryCredential()
	r.c.token, r.c.expiry = "b", r.now.Add(time.Hour)
	r.c.forcedAt, r.c.forcedToken = r.now, "a"
	r.run = func(context.Context) (string, time.Time, error) {
		t.Fatal("a client already refreshed the cache")
		return "", time.Time{}, nil
	}
	r.pause = func(ctx context.Context, delay time.Duration) error {
		if !r.c.mu.TryLock() {
			t.Fatal("cache locked while waiting for cooldown")
		}
		r.c.token = "c"
		r.c.mu.Unlock()
		r.now = r.now.Add(delay)
		return ctx.Err()
	}
	token, _, err := r.current(context.Background(), "b")
	if err != nil || token != "c" {
		t.Fatalf("did not reuse the new cached token: %q, %v", token, err)
	}
}

func TestCurrentThrottlesRepeatedRefusalOfSameToken(t *testing.T) {
	r := newRetryCredential()
	r.c.token, r.c.expiry = "old", r.now.Add(time.Hour)
	calls := 0
	r.run = func(context.Context) (string, time.Time, error) {
		calls++
		return "old", r.now.Add(time.Hour), nil
	}
	r.pause = func(context.Context, time.Duration) error {
		t.Fatal("an unchanged refused token should not wait to be retried immediately")
		return nil
	}
	for i := 0; i < 10; i++ {
		token, _, err := r.current(context.Background(), "old")
		if err != nil || token != "old" {
			t.Fatalf("token %q, error %v", token, err)
		}
	}
	if calls != 1 {
		t.Fatalf("same token caused %d forced plugin calls", calls)
	}
}

func TestBearerPreserves401OnPluginFailure(t *testing.T) {
	r := newRetryCredential()
	r.c.token, r.c.expiry = "old", r.now.Add(time.Hour)
	r.c.refreshAt = r.now.Add(time.Minute)
	r.run = func(context.Context) (string, time.Time, error) {
		r.now = r.now.Add(2 * time.Hour)
		return "", time.Time{}, errors.New("plugin failed")
	}
	body := &retryResponseBody{Reader: strings.NewReader("unauthorized")}
	b := bearer{c: r, next: retryTransportFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: body}, nil
	})}
	req, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := b.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || body.closed {
		t.Fatalf("lost original 401: %v, %v", resp, err)
	}
	_ = resp.Body.Close()
}

func TestBearerCloses401WhenBodyCannotBeRecreated(t *testing.T) {
	r := newRetryCredential()
	calls := 0
	r.run = func(context.Context) (string, time.Time, error) {
		calls++
		return fmt.Sprintf("token-%d", calls), r.now.Add(time.Hour), nil
	}
	body := &retryResponseBody{Reader: strings.NewReader("unauthorized")}
	b := bearer{c: r, next: retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		_ = req.Body.Close()
		return &http.Response{StatusCode: http.StatusUnauthorized, Body: body}, nil
	})}
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("cannot replay body")
	req.GetBody = func() (io.ReadCloser, error) { return nil, failure }
	resp, err := b.RoundTrip(req)
	if resp != nil || !errors.Is(err, failure) || !body.closed {
		t.Fatalf("failed GetBody: %v, %v, closed %v", resp, err, body.closed)
	}
}
