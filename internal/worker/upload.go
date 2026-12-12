package worker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// uploadAttempts bounds how often a seal sends one object: an answer of a store under load (408, 429, 5xx) or a lost
// connection is tried again after a growing pause, within the grant's life.
const uploadAttempts = 6

// retryableStatus is an answer that says the store did not take the request now, not that it refuses it.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// upload sends one object of the run with its create-only grant and answers the version the write made ("" where the
// grant names no version header). A transient answer or a lost connection is tried again. A 412 counts as written only
// if the broker finds the object with this body's size and SHA-256: the name is the run's own, so what holds it can be
// an earlier write of these bytes whose answer was lost, by an earlier attempt or by the HTTP client itself, which sends
// a request again on its own when an HTTP/2 connection or stream breaks after the store took it (GOAWAY, RST_STREAM),
// so even a first attempt's answer can be the 412 to its own repeat. Anything else under the name fails the upload.
func (j *Job) upload(ctx context.Context, g store.Grant, run, name string, body []byte) (string, error) {
	pause := time.Second
	var last error
	for attempt := range uploadAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("upload %s: %w (after: %w)", name, ctx.Err(), last)
			case <-time.After(pause):
			}
			pause *= 2
		}
		resp, err := store.Send(ctx, j.HTTP, g, body)
		if err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			last = fmt.Errorf("upload %s: %w", name, store.Keyless(err))
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		version := ""
		if g.VersionHeader != "" {
			version = resp.Header.Get(g.VersionHeader)
		}
		switch {
		case resp.StatusCode/100 == 2:
			if g.VersionHeader != "" && version == "" {
				return "", fmt.Errorf("upload %s: object storage answered %d without a version", name, resp.StatusCode)
			}
			return version, nil
		case resp.StatusCode == http.StatusPreconditionFailed:
			return j.writtenBefore(ctx, run, name, body)
		case retryableStatus(resp.StatusCode):
			last = fmt.Errorf("upload %s: object storage answered %d", name, resp.StatusCode)
		default:
			return "", fmt.Errorf("upload %s: object storage answered %d", name, resp.StatusCode)
		}
	}
	return "", last
}

// writtenBefore asks the broker whether an earlier write of this upload stored exactly body under name, and answers its
// version.
func (j *Job) writtenBefore(ctx context.Context, run, name string, body []byte) (string, error) {
	var answer broker.WrittenAnswer
	req := broker.Written{DataSet: j.DataSet, Run: run, Name: name, Size: int64(len(body)), SHA256: store.Checksum(body)}
	if err := j.Broker.Post(ctx, "/v1/written", req, &answer, answerLimit); err != nil {
		return "", err
	}
	if !answer.Written {
		return "", fmt.Errorf("upload %s: object storage answered 412, and its name holds not the bytes this upload sent", name)
	}
	return answer.VersionID, nil
}
