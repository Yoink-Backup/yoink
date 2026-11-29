// Package worker is what the coordinator's seal, fetch and materialize Jobs run in the data's namespace, and the
// tofu-state procedure's steps: the worker holds no provider key and no secret of its own. A seal asks the broker, with
// its projected ServiceAccount token, for the run's recipients and for one presigned request per object, encrypts the
// captured point before it leaves the namespace, uploads it in parts to the in-region repository and writes the
// manifest last. A fetch asks the broker for the point an open Restore names and decrypts it onto the run volume.
//
// No tool's output is printed or recorded, since it may quote data: a failed step records its name and exit status only.
package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Client calls the broker with the worker's token, which it reads at every call (the kubelet renews it).
type Client struct {
	URL       string
	TokenFile string
	HTTP      *http.Client
}

func (c *Client) call(ctx context.Context, path string, in, out any) error {
	token, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return fmt.Errorf("the ServiceAccount token: %w", err)
	}
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("the broker: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the broker refused %s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return json.Unmarshal(data, out)
}

// Job is one run of a worker.
type Job struct {
	Broker     *Client
	HTTP       *http.Client // for the grants: object storage, without a key
	DataSet    string
	Tier       string
	Interval   time.Duration
	Version    string
	TargetHTTP *http.Client // for a materialize step's target bucket
	// SourceHTTP reads an object set's source bucket; nil for a client whose transfers only the run's deadline bounds
	SourceHTTP *http.Client
	// ObjectWorkers is how many objects of a set a seal or a materialize moves at once (DefaultObjectWorkers for 0)
	ObjectWorkers int
	Now           func() time.Time
	Log           *slog.Logger
}

// step is a seal's failure with the step it failed at.
type step struct {
	name string
	err  error
}

func (s step) Error() string { return s.err.Error() }
func (s step) Unwrap() error { return s.err }

// at names the step an error failed at, unless an earlier step already named it: the first step that failed is the cause.
func at(name string, err error) error {
	var s step
	if err == nil || errors.As(err, &s) {
		return err
	}
	return step{name, err}
}

func (j *Job) put(ctx context.Context, g store.Grant, body []byte) error {
	resp, err := store.Send(ctx, j.HTTP, g, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("object storage answered %d", resp.StatusCode)
	}
	return nil
}

// uploader uploads the objects of the run begin began, each with its own grant.
func (j *Job) uploader(begin broker.BeginAnswer) func(context.Context, string, []byte) error {
	return func(ctx context.Context, name string, body []byte) error {
		var g store.Grant
		sums := store.SumsOf(body)
		req := broker.Upload{DataSet: j.DataSet, Run: begin.Run, Name: name, SHA256: sums.SHA256, MD5: sums.MD5}
		if err := j.Broker.call(ctx, "/v1/upload", req, &g); err != nil {
			return err
		}
		if err := j.put(ctx, g, body); err != nil {
			return fmt.Errorf("upload %s: %w", name, err)
		}
		return nil
	}
}
