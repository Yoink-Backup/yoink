package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// listPlanEnv is the variable the coordinator hands a list Job's container its plan in (coordinator.ListPlanEnv).
const listPlanEnv = "YOINK_LIST_PLAN"

// listPlan reads a list Job container's plan, which the coordinator puts into its environment, into to.
func listPlan(args []string, name string, to any) error {
	if len(args) != 0 {
		return errors.New(name + " takes no arguments: it reads its plan from " + listPlanEnv)
	}
	raw := os.Getenv(listPlanEnv)
	if raw == "" {
		return errors.New(name + " has no plan in " + listPlanEnv)
	}
	return json.Unmarshal([]byte(raw), to)
}

// listStep runs one step of a procedure's list action inside the tool's own image: the tool's standard output becomes
// the step's file of /work, its standard error the container's log. A step that fails writes why, and the declared
// class of its failure, into termination, its container's termination message, when the container has one: the
// report's container never runs after a failed step, so the coordinator reads the class there.
func listStep(ctx context.Context, args []string, stderr io.Writer, termination string) error {
	var plan externalpoints.StepPlan
	err := listPlan(args, "list-step", &plan)
	if err == nil {
		err = externalpoints.RunStep(ctx, plan, "/work", stderr, externalpoints.RetryWaits)
	}
	if err != nil {
		if _, statErr := os.Stat(termination); statErr == nil {
			_ = writeStepReport("", termination, err)
		}
	}
	return err
}

// listReport ends a list Job: it maps the files the steps left in /work to points as the procedure declares and
// prints the listing's report, which the coordinator reads from the container's log.
func listReport(args []string, stdout io.Writer) error {
	var mapping externalpoints.Mapping
	if err := listPlan(args, "list-report", &mapping); err != nil {
		return err
	}
	return externalpoints.Report(mapping, "/work", stdout)
}

// externalStep runs one step of a procedure's restore, verify or release action of external points inside the tool's
// own image (externalpoints.RunAction).
func externalStep(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var plan externalpoints.ActionPlan
	if err := listPlan(args, "external-step", &plan); err != nil {
		return err
	}
	return externalpoints.RunAction(ctx, plan, "/work", stdout, stderr, time.Now)
}

// externalReport ends the Job of a restore, verify or release action: it prints the run's report, the copy a restore
// made and the step that failed, which the coordinator reads from the container's log.
func externalReport(args []string, stdout io.Writer) error {
	var plan externalpoints.ReportPlan
	if err := listPlan(args, "external-report", &plan); err != nil {
		return err
	}
	return externalpoints.ReportRun(plan, "/work", stdout)
}

// externalAccessReport ends an access Job: it prints what the access action's files show of the one copy it read,
// which the coordinator reads from the container's log.
func externalAccessReport(args []string, stdout io.Writer) error {
	var plan externalpoints.AccessPlan
	if err := listPlan(args, "external-access-report", &plan); err != nil {
		return err
	}
	return externalpoints.ReportAccess(plan, "/work", stdout)
}
