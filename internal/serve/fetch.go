package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// fetchPoint runs a coordinator's fetch Job: it restores the point an open Restore asks for onto the run volume and
// reports what it restored as the container's termination message.
func fetchPoint(ctx context.Context, job *worker.Job, point, dir, out string) error {
	if point == "" {
		return errors.New("worker fetch needs --recovery-point")
	}
	fetched, fetchErr := job.Fetch(ctx, worker.FetchInput{Point: point, Dir: dir, Out: out})
	var report api.StepReport
	if fetchErr != nil {
		report = failedReport(fetchErr)
	} else {
		raw, err := json.Marshal(fetched)
		if err != nil {
			return err
		}
		report.Result = raw
	}
	if out, err := json.Marshal(report); err == nil && len(out) <= reportLimit {
		_ = os.WriteFile("/dev/termination-log", out, 0o644)
	} else if fetchErr == nil {
		return errors.New("the fetch's report exceeds the termination message limit")
	}
	return fetchErr
}

// serverEnded reports why a run's stream server failed as its container's termination message, where the coordinator
// reads it, and answers the failure.
func serverEnded(err error) error {
	if err == nil {
		return nil
	}
	if out, jerr := json.Marshal(failedReport(err)); jerr == nil {
		if _, statErr := os.Stat("/dev/termination-log"); statErr == nil {
			_ = os.WriteFile("/dev/termination-log", out, 0o644)
		}
	}
	return err
}
