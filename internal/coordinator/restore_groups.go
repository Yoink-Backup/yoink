package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// phaseGroups groups a phase's actions of the frozen procedure as their steps run, each run as account (groupSteps).
func phaseGroups(c enrollment.CaptureCatalog, phase, account string) ([]stepGroupRange, error) {
	var spec struct {
		Actions map[string][]json.RawMessage `json:"actions"`
	}
	if err := api.Decode(c.Procedure.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	traits, err := actionTraits(phase, spec.Actions[phase], account)
	if err != nil {
		return nil, declaration(err)
	}
	return groupSteps(traits), nil
}

// PhaseGroups are the groups of a phase's steps of the frozen procedure, each a [start, end) range of step indexes from
// 0, as a Restore runs them: the steps of one group run in one Pod, one after the other, and share its /tmp.
func PhaseGroups(c enrollment.CaptureCatalog, phase, account string) ([][2]int, error) {
	groups, err := phaseGroups(c, phase, account)
	out := make([][2]int, 0, len(groups))
	for _, g := range groups {
		out = append(out, [2]int{g.Start, g.End})
	}
	return out, err
}

// runRestoreGroup releases and observes one group of a Restore's steps in one Job and records each step on the Restore
// as its container ends. succeeded runs once for each step that succeeded, before the Restore records it so with the
// message it returns (a prepare step's secrets, an into step's checks); an error it returns fails that step. It reports whether every step of the
// group succeeded; a failed step fails the group, and the steps after it end as never run.
func (r *Runner) runRestoreGroup(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, catalog []byte,
	release stepRelease, status *restoreStatus, succeeded func(int, StepStatus) (string, error)) (bool, error) {
	all := true
	for _, st := range release.Steps {
		switch stepState(*status, st.Label) {
		case api.Succeeded:
		case api.Failed:
			return false, failure.Classed(failure.Class(stepReasonOf(*status, st.Label)), fmt.Errorf("%s failed", st.Label))
		default:
			all = false
		}
	}
	if all {
		return true, nil
	}
	// releasing is idempotent and the steps' documents deterministic: every pass gets the same digests back
	released, err := r.release(ctx, c, catalog, release)
	if err != nil {
		return false, err
	}
	labels := make([]string, len(release.Steps))
	steps := make([]StepStatus, len(release.Steps))
	members := make([]*StepStatus, len(release.Steps))
	for i, st := range release.Steps {
		labels[i] = st.Label
		state := stepState(*status, st.Label)
		if state == "" {
			setStep(status, st.Label, api.Running, "", r.Now())
		}
		setStepReplacements(status, st.Label, released[i].Runtime)
		steps[i] = StepStatus{Job: release.Name, Digest: released[i].Digest, State: StepReleased, Attempts: stepAttempts(*status, st.Label)}
		if state == api.Succeeded {
			steps[i].State = StepSucceeded
		}
		members[i] = &steps[i]
	}
	before := make([]bool, len(steps))
	for i := range steps {
		before[i] = steps[i].State == StepSucceeded
	}
	done, err := r.observe(ctx, restore, release.Name, labels, members)
	var failedErr error
	for i, st := range release.Steps {
		setAttempts(status, st.Label, steps[i].Attempts)
		if before[i] || failedErr != nil {
			continue
		}
		switch steps[i].State {
		case StepSucceeded:
			message, err := succeeded(i, steps[i])
			if err != nil {
				if transient(err) {
					return false, err
				}
				failedErr = failStep(status, st.Label, classOf(err, failure.PlatformError), err, r.Now())
				continue
			}
			setStep(status, st.Label, api.Succeeded, message, r.Now())
		case StepFailed:
			failedErr = failStep(status, st.Label, failure.Class(steps[i].Reason), errors.New(steps[i].Message), r.Now())
		case StepStopped:
			setStep(status, st.Label, api.RunStopped, steps[i].Message, r.Now())
		}
	}
	if err != nil {
		return false, err
	}
	if failedErr != nil || done {
		// what the steps were granted ends with them
		if release.Granted != nil {
			if err := r.releaseGranted(ctx, restore.GetNamespace(), release.Name); err != nil {
				return false, err
			}
		}
	}
	if failedErr != nil {
		return false, failedErr
	}
	return done, nil
}
