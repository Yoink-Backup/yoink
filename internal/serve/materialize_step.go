package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// materializePoint runs a coordinator's materialize Job: it puts one object set of the fetched point back into a
// directory of the run volume or, with a target credential directory, into a bucket (all of it, or a restore test's
// sample after it checked every object), and reports what it did as the container's termination message.
func materializePoint(ctx context.Context, job *worker.Job, in worker.MaterializeInput, target string) error {
	if in.Point == "" || in.Artifact == "" || (in.Dir == "") == (target == "") {
		return errors.New("worker materialize needs --recovery-point, --artifact and one of --materialize-dir and --target")
	}
	if target != "" {
		src, err := bucketSource(target)
		if err != nil {
			return err
		}
		in.Target = &src
	}
	done, err := job.Materialize(ctx, in)
	var report api.StepReport
	if err != nil {
		report = failedReport(err)
	} else if report.Result, err = json.Marshal(done); err != nil {
		return err
	}
	if out, mErr := json.Marshal(report); mErr == nil {
		_ = os.WriteFile("/dev/termination-log", out, 0o644)
	}
	return err
}
