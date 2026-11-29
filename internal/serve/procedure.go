package serve

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/procedure"
)

// reportLimit is what Kubernetes keeps of a container's termination message.
const reportLimit = 4096

// failedReport is the report of a failed program: its error, cut to half the termination message, and its class.
func failedReport(err error) api.StepReport {
	report := api.StepReport{Error: err.Error(), Class: string(failure.ClassOf(err))}
	if len(report.Error) > reportLimit/2 {
		report.Error = report.Error[:reportLimit/2]
	}
	return report
}

// The Job or guest launcher supplies the digest independently of the read-only
// step mount and runs the binary inside the approved image selected by the plan.
func runProcedureStep(ctx context.Context, args []string) error {
	fs := flagset.New("procedure-step", flag.ContinueOnError)
	pin := fs.String("digest", "", "SHA-256 of the frozen step document supplied by the launcher")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pin == "" || fs.NArg() != 0 {
		return errors.New("procedure-step needs --digest")
	}
	err := procedure.ExecuteFile(ctx, api.PlanDir+"/step.json", *pin, "/point", "/work", api.AttemptDir)
	if _, statErr := os.Stat("/dev/termination-log"); statErr == nil {
		if reportErr := writeStepReport(api.AttemptDir, "/dev/termination-log", err); reportErr != nil && err == nil {
			return reportErr
		}
	}
	return err
}

// writeStepReport writes a step container's termination message: the frozen step's result or why it failed. The
// coordinator chains steps by it, so a result that does not fit fails the step instead of being cut.
func writeStepReport(attempt, message string, runErr error) error {
	var report api.StepReport
	if runErr != nil {
		report = failedReport(runErr)
	} else {
		f, err := os.Open(filepath.Join(attempt, "result.json"))
		if err != nil {
			return err
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, reportLimit+1))
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return errors.New("step result is no JSON document")
		}
		report.Result = raw
	}
	out, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if len(out) > reportLimit {
		return errors.New("step result exceeds the termination message limit")
	}
	return os.WriteFile(message, out, 0o644)
}

// procedureDone is a step Pod's one container: its steps ran in its init containers, in order, and each one's report is
// its own termination message, so it only ends the Pod.
func procedureDone(args []string) error {
	if len(args) != 0 {
		return errors.New("procedure-done takes no arguments")
	}
	return nil
}
