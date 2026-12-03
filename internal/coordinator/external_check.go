package coordinator

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// CheckExternalPoints runs the checks the coordinator runs on a policy of external points and its procedure, when it
// builds each action's Job, over a render's objects: every step of every action with the values its action gives it,
// such as the policy's source, a point's outputs and the copy's outputs the procedure declares. A step the coordinator
// would refuse is an error that names the policy, the action and the step, so a render fails before a cluster runs
// it. A policy whose procedure the render does not hold is left to the cluster.
func CheckExternalPoints(objects []map[string]any) error {
	procedures := map[string]map[string]any{}
	runtimes := map[string]runtimeFiles{}
	for _, o := range objects {
		kind, _ := o["kind"].(string)
		name, _ := o["metadata"].(map[string]any)["name"].(string)
		switch kind {
		case "ClusterBackupProcedure":
			procedures[name] = o
		case "ClusterBackupRuntime":
			var spec struct {
				Files runtimeFiles `json:"files"`
			}
			if err := api.Decode(o, &spec, "spec"); err == nil {
				runtimes[name] = spec.Files
			}
		}
	}
	var errs []error
	for _, o := range objects {
		if kind, _ := o["kind"].(string); kind != "ExternalPointPolicy" {
			continue
		}
		name, _ := o["metadata"].(map[string]any)["name"].(string)
		if err := checkPolicy(o, procedures, runtimes); err != nil {
			errs = append(errs, fmt.Errorf("ExternalPointPolicy %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// runtimeFiles is what a runtime of the render adds to its steps: files by name at a path.
type runtimeFiles struct {
	MountPath string            `json:"mountPath"`
	Items     map[string]string `json:"items"`
}

// runsHeldFiles refuses a step that runs a file under its runtime's files path that the runtime does not declare
// there: its tool would find no file. A runtime the render does not hold is the cluster's to check.
func runsHeldFiles(step externalStep, procRuntime externalRef, runtimes map[string]runtimeFiles) error {
	ref := procRuntime
	if step.RuntimeRef != nil {
		ref = *step.RuntimeRef
	}
	f, ok := runtimes[ref.Name]
	if !ok || f.MountPath == "" {
		return nil
	}
	prefix := strings.TrimSuffix(f.MountPath, "/") + "/"
	for _, arg := range step.Exec {
		if !strings.HasPrefix(arg, prefix) {
			continue
		}
		if _, held := f.Items[strings.TrimPrefix(arg, prefix)]; !held {
			return fmt.Errorf("it runs %s, which the runtime %s does not hold at %s", arg, ref.Name, f.MountPath)
		}
	}
	return nil
}

func checkPolicy(policy map[string]any, procedures map[string]map[string]any, runtimes map[string]runtimeFiles) error {
	var spec listPolicy
	if err := api.Decode(policy, &spec, "spec"); err != nil {
		return err
	}
	if spec.ProcedureRef.Kind != "ClusterBackupProcedure" {
		return errors.New("the policy names no ClusterBackupProcedure")
	}
	obj, ok := procedures[spec.ProcedureRef.Name]
	if !ok {
		return nil
	}
	var proc listProcedure
	if err := api.Decode(obj, &proc, "spec"); err != nil {
		return fmt.Errorf("the procedure %s: %w", spec.ProcedureRef.Name, err)
	}
	if proc.Points != api.PointsExternal || len(proc.Actions.List) == 0 || proc.ExternalPoints == nil {
		return fmt.Errorf("the procedure %s is none of External points with a list action", spec.ProcedureRef.Name)
	}
	var errs []error
	check := func(action string, steps []externalStep, plan func(i int, step externalStep) (any, error)) {
		for i, step := range steps {
			if _, err := plan(i, step); err != nil {
				errs = append(errs, fmt.Errorf("%s step %d: %w", action, i+1, err))
			}
			if err := runsHeldFiles(step, proc.RuntimeRef, runtimes); err != nil {
				errs = append(errs, fmt.Errorf("%s step %d: %w", action, i+1, err))
			}
		}
	}
	check("list", proc.Actions.List, func(_ int, step externalStep) (any, error) { return listStepPlan(step, spec.Source) })
	restorable := spec.Credentials != nil && spec.Credentials.RestoreSecretRef != nil && spec.Credentials.RestoreSecretRef.Name != "" &&
		len(proc.Actions.Restore) > 0 && len(proc.Actions.Release) > 0 && proc.ExternalPoints.Copy != nil
	if !restorable {
		return errors.Join(errs...) // its points are observed only
	}
	run := externalRun{spec: spec, proc: proc}
	// a point and a copy with every value the procedure declares of them
	point := externalpoints.Point{ID: "point", Location: "location", Outputs: map[string]string{}}
	for k := range proc.ExternalPoints.Points.Outputs {
		point.Outputs[k] = "output"
	}
	name := externalpoints.CopyName("00000000-0000-0000-0000-000000000000")
	c := externalpoints.Copy{ID: "copy", Name: name, Outputs: map[string]string{}}
	if st := proc.ExternalPoints.Copy.State; st != nil {
		for _, k := range slices.Concat(slices.Collect(maps.Keys(st.Outputs)), slices.Collect(maps.Keys(st.FileOutputs))) {
			c.Outputs[k] = "output"
		}
	}
	restore := restoreScalars(spec, point, "resource", name)
	keeps := append(restoreKeeps(copyMapping(run)), runKeeps(run)...)
	check("restore", proc.Actions.Restore, func(i int, step externalStep) (any, error) {
		return actionPlan(externalpoints.ActionRestore, i, step, restore, externalpoints.ActionPlan{}, keeps...)
	})
	verify := copyScalars(spec.Source, c)
	check("verify", proc.Actions.Verify, func(i int, step externalStep) (any, error) {
		return verifyPlan(i, step, verify, externalpoints.ActionPlan{}, runKeeps(run))
	})
	release := releaseScalars(spec, c, point.Location)
	check("release", proc.Actions.Release, func(i int, step externalStep) (any, error) {
		return actionPlan(externalpoints.ActionRelease, i, step, release, externalpoints.ActionPlan{})
	})
	closing := closeScalars(spec, c, point.Location)
	check("close", proc.Actions.Close, func(i int, step externalStep) (any, error) {
		return actionPlan(externalpoints.ActionClose, i, step, closing, externalpoints.ActionPlan{}, runKeeps(run)...)
	})
	inspect := inspectScalars(spec, point.Location, name)
	check("inspect", proc.Actions.Inspect, func(i int, step externalStep) (any, error) {
		return actionPlan(externalpoints.ActionInspect, i, step, inspect, externalpoints.ActionPlan{}, "copy.id")
	})
	return errors.Join(errs...)
}
