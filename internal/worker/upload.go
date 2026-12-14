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
// connection is tried again after a growing pause.
const uploadAttempts = 6

// grantMargin is how long a grant must still be valid to be sent: one that expires sooner is asked for again.
const grantMargin = time.Minute

// DefaultUploadAttemptFor is how long one attempt of an upload waits for its answer when the Job names no time: a part
// holds at most repository.PartSize bytes, which a working connection sends in seconds, while one that died without a
// reset gives no answer until the HTTP client's own timeout.
const DefaultUploadAttemptFor = 5 * time.Minute

func (j *Job) uploadAttemptFor() time.Duration {
	if j.UploadAttemptFor > 0 {
		return j.UploadAttemptFor
	}
	return DefaultUploadAttemptFor
}

// grantSource asks the broker for a fresh grant of one upload.
type grantSource func(context.Context) (store.Grant, error)

// valid says whether g may still be sent at now: it expires grantMargin later or after.
func valid(g store.Grant, now time.Time) bool { return g.Expires.After(now.Add(grantMargin)) }

// retryableStatus is an answer that says the store did not take the request now, not that it refuses it.
func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// upload sends one object of the run with a create-only grant from grant and answers the version the write made (""
// where the grant names no version header). A transient answer, a lost connection or an attempt without an answer after
// uploadAttemptFor is tried again. Each attempt sends a grant valid for grantMargin more: an attempt can outlast the
// grant it began with (one without an answer until uploadAttemptFor), and the store refuses an expired
// grant (403). A 403 is tried again once with a fresh grant, since a grant can also expire on its way; a second fails
// the upload. A 412 counts as written only if the broker finds the object with this body's size and SHA-256: the name
// is the run's own, so what holds it can be an earlier write of these bytes whose answer was lost, by an earlier
// attempt or by the HTTP client itself, which sends a request again on its own when an HTTP/2 connection or stream
// breaks after the store took it (GOAWAY, RST_STREAM), so even a first attempt's answer can be the 412 to its own
// repeat. Anything else under the name fails the upload.
func (j *Job) upload(ctx context.Context, grant grantSource, run, name string, body []byte) (string, error) {
	pause := time.Second
	var g store.Grant
	var last error
	refused, wait := false, false
	for range uploadAttempts {
		if wait {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("upload %s: %w (after: %w)", name, ctx.Err(), last)
			case <-time.After(pause):
			}
			pause *= 2
		}
		wait = true
		if !valid(g, j.Now()) {
			fresh, err := grant(ctx)
			if err != nil {
				return "", err
			}
			g = fresh
		}
		resp, err := j.send(ctx, g, body)
		if err != nil {
			if ctx.Err() != nil {
				return "", err
			}
			last = fmt.Errorf("upload %s: %w", name, store.Keyless(err))
			continue
		}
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
		case resp.StatusCode == http.StatusForbidden && !refused:
			// the store did not say it is busy: the next attempt sends a fresh grant at once
			refused, wait = true, false
			g = store.Grant{}
			last = fmt.Errorf("upload %s: object storage answered %d", name, resp.StatusCode)
		case retryableStatus(resp.StatusCode):
			last = fmt.Errorf("upload %s: object storage answered %d", name, resp.StatusCode)
		default:
			return "", fmt.Errorf("upload %s: object storage answered %d", name, resp.StatusCode)
		}
	}
	return "", last
}

// send makes one attempt of an upload, given up after uploadAttemptFor without an answer, and answers the store's
// response with its body read and closed.
func (j *Job) send(ctx context.Context, g store.Grant, body []byte) (*http.Response, error) {
	attempt, cancel := context.WithTimeout(ctx, j.uploadAttemptFor())
	defer cancel()
	resp, err := store.Send(attempt, j.HTTP, g, body)
	if err != nil {
		return nil, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return resp, nil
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
