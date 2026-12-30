// Package worker is what the coordinator's seal and fetch Jobs run in the data's namespace: the worker holds no
// provider key and no secret of its own. A seal asks the broker, with
// its projected ServiceAccount token, for the run's recipients and for one presigned request per object, encrypts the
// captured point before it leaves the namespace, uploads it in parts to the in-region repository and writes the
// manifest last. A fetch asks the broker for the point an open Restore names and serves its artifacts to the steps;
// neither holds an artifact on a run volume: they stream (stream.go).
//
// No tool's output is printed or recorded, since it may quote data: a failed step records its name and exit status only.
package worker

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// answerLimit bounds what a worker reads of one broker answer.
const answerLimit = 64 << 20

// Job is one run of a worker.
type Job struct {
	Broker  *broker.Client
	HTTP    *http.Client // for the grants: object storage, without a key
	DataSet string
	// Site is the site whose copy of the point a fetch and its stream server read, where the Restore's schedule names
	// one; empty for the capture site's.
	Site     string
	Tier     string
	Interval time.Duration
	Version  string
	// ObjectWorkers is how many chunks a seal stores at once (DefaultObjectWorkers for 0)
	ObjectWorkers int
	// CheckpointEvery and CheckpointFiles are how long and how many of a directory artifact's files after its last
	// checkpoint segment a capture's stream server writes the next (DefaultCheckpointEvery and DefaultCheckpointFiles
	// for 0)
	CheckpointEvery time.Duration
	CheckpointFiles int
	// UploadAttemptFor is how long one attempt of an upload waits for its answer before it is sent again
	// (DefaultUploadAttemptFor for 0)
	UploadAttemptFor time.Duration
	// ReadSummaryEvery is how often a restore's stream server logs a summary of its chunk reads
	// (DefaultReadSummaryEvery for 0)
	ReadSummaryEvery time.Duration
	Now              func() time.Time
	Log              *slog.Logger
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

// uploader uploads the objects of the run begin began, each with its own grants.
func (j *Job) uploader(begin broker.BeginAnswer) func(context.Context, string, []byte) error {
	return func(ctx context.Context, name string, body []byte) error {
		sums := store.SumsFor(body, begin.Checksums)
		_, err := j.upload(ctx, j.grants(begin, broker.UploadObject{Name: name, SHA256: sums.SHA256, MD5: sums.MD5}), begin.Run, name, body)
		return err
	}
}

// grants asks the broker for a fresh grant of one object of the run begin began at each call.
func (j *Job) grants(begin broker.BeginAnswer, o broker.UploadObject) grantSource {
	req := broker.Upload{DataSet: j.DataSet, Run: begin.Run, Name: o.Name, SHA256: o.SHA256, MD5: o.MD5}
	return func(ctx context.Context) (store.Grant, error) {
		var g store.Grant
		err := j.Broker.Post(ctx, "/v1/upload", req, &g, answerLimit)
		return g, err
	}
}

// grantOnce answers first, a grant the broker already issued, while it is valid for grantMargin more, and then fresh
// grants of its object.
func (j *Job) grantOnce(first store.Grant, begin broker.BeginAnswer, o broker.UploadObject) grantSource {
	fresh := j.grants(begin, o)
	used := false
	return func(ctx context.Context) (store.Grant, error) {
		if !used {
			used = true
			if valid(first, j.Now()) {
				return first, nil
			}
		}
		return fresh(ctx)
	}
}
