package broker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// DefaultRetryFor is how long a call waits for a broker that is unreachable or unavailable: long enough for a rollout or
// a restart of the broker, short enough that a broker that is gone fails the run.
const DefaultRetryFor = 5 * time.Minute

// Client calls the broker with a projected ServiceAccount token (audience backup-broker), which it reads at every call
// (the kubelet renews it). A call the broker cannot have received (no connection) or that it answers 503 is tried again
// for up to RetryFor, so a broker that rolls out or restarts while a run asks it fails no run.
type Client struct {
	URL       string
	TokenFile string
	HTTP      *http.Client
	// RetryFor bounds the waiting for an unreachable or unavailable broker (DefaultRetryFor for 0)
	RetryFor time.Duration
}

// Post sends in as JSON to path and decodes the broker's answer, at most limit bytes, into out.
func (c *Client) Post(ctx context.Context, path string, in, out any, limit int64) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, http.MethodPost, path, body, out, limit)
}

// Get asks path, its query included, and decodes the broker's answer, at most limit bytes, into out.
func (c *Client) Get(ctx context.Context, path string, out any, limit int64) error {
	return c.do(ctx, http.MethodGet, path, nil, out, limit)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any, limit int64) error {
	retryFor := c.RetryFor
	if retryFor <= 0 {
		retryFor = DefaultRetryFor
	}
	deadline := time.Now().Add(retryFor)
	wait := 250 * time.Millisecond
	for {
		again, err := c.once(ctx, method, path, body, out, limit)
		if !again || time.Now().Add(wait).After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (after: %w)", ctx.Err(), err)
		case <-time.After(wait):
		}
		wait = min(2*wait, 10*time.Second)
	}
}

// once makes one call and answers whether a failure is worth another: the broker was not reached or is unavailable.
func (c *Client) once(ctx context.Context, method, path string, body []byte, out any, limit int64) (bool, error) {
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return false, fmt.Errorf("the ServiceAccount token: %w", err)
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.URL, "/")+path, reader)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		// not a *url.Error: store.Keyless would read one as an object storage's
		var u *url.Error
		if errors.As(err, &u) {
			err = fmt.Errorf("%s: %w", u.Op, u.Err)
		}
		return unreached(err) && ctx.Err() == nil, fmt.Errorf("the broker: %w", err)
	}
	defer resp.Body.Close()
	data, err := store.ReadLimited(resp.Body, limit)
	if err != nil {
		return false, fmt.Errorf("the broker's answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		refused := fmt.Errorf("the broker refused %s: %d %s", strings.SplitN(path, "?", 2)[0], resp.StatusCode, strings.TrimSpace(string(data)))
		return resp.StatusCode == http.StatusServiceUnavailable, refused
	}
	if err := json.Unmarshal(data, out); err != nil {
		return false, fmt.Errorf("the broker's answer: %w", err)
	}
	return false, nil
}

// unreached is a failure to connect, before the broker could read a byte of the request: trying again repeats nothing.
func unreached(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}
