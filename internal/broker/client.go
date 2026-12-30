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

// once makes one call and answers whether a failure is worth another: the broker was not reached or is unavailable,
// or a repeatable request got no answer.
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
		return (unreached(err) || repeatable[path]) && ctx.Err() == nil, fmt.Errorf("the broker: %w", err)
	}
	defer resp.Body.Close()
	data, err := store.ReadResponse(resp, limit)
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

// repeatable are the requests that only read or grant: sending one again changes nothing, so one that got no answer,
// whose connection broke or that outlasted the client's timeout, as on a connection to a broker Pod a rollout removed,
// is sent again. Any other request, such as a run's begin, is sent again only when it never reached the broker.
var repeatable = map[string]bool{
	"/v1/read": true, "/v1/objects": true, "/v1/upload": true, "/v1/uploads": true, "/v1/written": true,
	"/v1/catalog": true, "/v1/chain": true, "/v1/pick": true, "/v1/oldest": true,
}

// unreached is a failure to connect, before the broker could read a byte of the request: trying again repeats nothing.
func unreached(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// DownloadError is the broker's refusal of a download: its HTTP status and message.
type DownloadError struct {
	Status  int
	Message string
}

func (e *DownloadError) Error() string {
	return fmt.Sprintf("the broker refused the download: %d %s", e.Status, e.Message)
}

// Download asks the broker for a range of a point's file or tar (download.go) and returns its answer to stream, which
// the caller closes; a refusal is a *DownloadError. A broker that could not be reached is tried again as for Post.
func (c *Client) Download(ctx context.Context, in DownloadRequest) (*http.Response, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	retryFor := c.RetryFor
	if retryFor <= 0 {
		retryFor = DefaultRetryFor
	}
	deadline := time.Now().Add(retryFor)
	wait := 250 * time.Millisecond
	for {
		resp, err := c.downloadOnce(ctx, body)
		var refused *DownloadError
		again := err != nil && (unreached(err) || errors.As(err, &refused) && refused.Status == http.StatusServiceUnavailable)
		if !again || time.Now().Add(wait).After(deadline) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w (after: %w)", ctx.Err(), err)
		case <-time.After(wait):
		}
		wait = min(2*wait, 10*time.Second)
	}
}

func (c *Client) downloadOnce(ctx context.Context, body []byte) (*http.Response, error) {
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("the ServiceAccount token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+"/v1/download", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			return nil, fmt.Errorf("%s: %w", u.Op, u.Err)
		}
		return nil, fmt.Errorf("the broker: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, &DownloadError{Status: resp.StatusCode, Message: strings.TrimSpace(string(message))}
	}
	return resp, nil
}
