package coordinator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// DefaultRestoreMaxAge is how old a policy's restore credential may grow unless the policy says (restoreMaxAge).
	DefaultRestoreMaxAge = 2 * time.Hour
	// releaseRetry is the least time between two attempts to release a copy, and between two looks for a lost one.
	releaseRetry = 10 * time.Minute
	// publicReleaseRetry is the least time between two attempts to release a copy that is not shown reachable only
	// privately: its exposure is the cost of every minute.
	publicReleaseRetry = time.Minute
	// lostCopySearch is how long after its restore steps ended a copy they did not report is looked for: a copy that
	// a listing started after that time does not hold was never made.
	lostCopySearch = time.Hour
	// labelExternalRestore names, on the Jobs of a Restore of an external point, the Restore's policy. They never
	// carry LabelExternalPolicy, which marks the Jobs whose report is a listing.
	labelExternalRestore = "external-restore"
)

// restoreExternal is a Restore's status.external: what the restore of an external point did at the points' maker.
// It is the restore's record: the point, the copy, how long the copy was reachable publicly and whether it is gone.
type restoreExternal struct {
	// CopyName is the name the coordinator gives the copy, before any step runs.
	CopyName string                `json:"copyName,omitempty"`
	Point    *restoreExternalPoint `json:"point,omitempty"`
	// Copy is the copy as the restore steps reported it; only its ID ever reaches a release.
	Copy *externalpoints.Copy `json:"copy,omitempty"`
	// ExposedSeconds is how long the steps showed the copy admitting addresses beyond the policy's allowed ones (any
	// address, without an allowed list): the stretches the restore steps ended, and each one ExposedSince opened,
	// once it ends. It is the measure the exposure metric follows while a stretch is open.
	ExposedSeconds *int64 `json:"exposedSeconds,omitempty"`
	// Isolation says who isolates the copy: the points' maker ("provider"), never the platform's own check.
	Isolation string `json:"isolation,omitempty"`
	// CredentialAgeSeconds is how old the restore credential was when the restore started.
	CredentialAgeSeconds int64 `json:"credentialAgeSeconds,omitempty"`
	// Released is when a release removed the copy; ReleaseAttempts and ReleaseTried count and date the attempts.
	Released        string `json:"released,omitempty"`
	ReleaseAttempts int    `json:"releaseAttempts,omitempty"`
	ReleaseTried    string `json:"releaseTried,omitempty"`
	// Unreleased says why a copy may still exist at the points' maker.
	Unreleased string `json:"unreleased,omitempty"`
	// PublicSince is since when a copy of this restore counts as reachable publicly: from the start of the restore
	// steps until a step shows the copy reachable only privately, it is released, or it is known that none was made.
	PublicSince string `json:"publicSince,omitempty"`
	// ExposedSince is since when a step's state showed the copy reachable publicly, while no later one showed it
	// private: the exposure its maker reported, which a copy still being provisioned without an endpoint lacks.
	ExposedSince string `json:"exposedSince,omitempty"`
	// Closed is when the procedure's close action showed a kept copy reachable only privately.
	Closed string `json:"closed,omitempty"`
	// ExposedRelease is when the coordinator ended the restore because the policy's listing showed the copy admitting
	// addresses beyond the allowed ones for longer than the policy allows (copyAccess.releaseExposedAfter): the copy
	// is released, whatever the mode.
	ExposedRelease string `json:"exposedRelease,omitempty"`
	// FindAttempts and FindTried count and date the looks for a copy the restore steps did not report.
	FindAttempts int    `json:"findAttempts,omitempty"`
	FindTried    string `json:"findTried,omitempty"`
}

// endExposure ends the stretch ExposedSince opened, at now, and adds it to ExposedSeconds.
func (x *restoreExternal) endExposure(now time.Time) {
	since, err := time.Parse(time.RFC3339, x.ExposedSince)
	x.ExposedSince = ""
	if err != nil {
		return
	}
	seconds := max(int64(now.Sub(since)/time.Second), 0)
	if x.ExposedSeconds != nil {
		seconds += *x.ExposedSeconds
	}
	x.ExposedSeconds = &seconds
}

type restoreExternalPoint struct {
	ID       string `json:"id"`
	Created  string `json:"created,omitempty"`
	Location string `json:"location,omitempty"`
}

// externalSet reads a Restore's DataSet and reports whether its points are External.
func (r *Runner) externalSet(ctx context.Context, namespace, name string) (*unstructured.Unstructured, bool, error) {
	ds, err := r.Platform.Resource(BoundSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	points, _, _ := unstructured.NestedString(ds.Object, "spec", "points")
	return ds, points == api.PointsExternal, nil
}

// externalRun is what a Restore of an external point runs with: its DataSet's policy and procedure.
type externalRun struct {
	policy    *unstructured.Unstructured
	spec      listPolicy
	proc      listProcedure
	resource  string
	subject   api.StoreRef
	namespace string
	// image is the platform image the run's Jobs run, a change test's step image; empty, the Lister's own.
	image string
}

func (r *Runner) externalRun(ctx context.Context, ds *unstructured.Unstructured) (externalRun, error) {
	run := externalRun{resource: ds.GetAnnotations()[AnnotationExternalResource], namespace: ds.GetNamespace()}
	name := ds.GetLabels()[LabelExternalPolicy]
	if name == "" || run.resource == "" {
		return run, declaration(errors.New("the DataSet names no ExternalPointPolicy and resource: its points are observed only"))
	}
	var set struct {
		SubjectRef api.StoreRef `json:"subjectRef"`
	}
	if err := api.Decode(ds.Object, &set, "spec"); err != nil {
		return run, err
	}
	run.subject = set.SubjectRef
	policy, err := r.Platform.Resource(Policies).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return run, declaration(fmt.Errorf("the ExternalPointPolicy %s does not exist", name))
	}
	if err != nil {
		return run, err
	}
	run.policy = policy
	if err := api.Decode(policy.Object, &run.spec, "spec"); err != nil {
		return run, declaration(err)
	}
	if c := run.spec.Credentials; c == nil || c.RestoreSecretRef == nil || c.RestoreSecretRef.Name == "" {
		return run, declaration(fmt.Errorf("the ExternalPointPolicy %s names no restore credential (credentials.restoreSecretRef): its points are observed only", name))
	}
	if run.proc, err = r.External.procedure(ctx, run.spec); err != nil {
		if apierrors.IsNotFound(err) || !transient(err) {
			return run, declaration(err)
		}
		return run, err
	}
	if len(run.proc.Actions.Restore) == 0 || len(run.proc.Actions.Release) == 0 || run.proc.ExternalPoints.Copy == nil {
		return run, declaration(fmt.Errorf("the procedure %s declares no restore and release actions with externalPoints.copy: its points are observed only", run.spec.ProcedureRef.Name))
	}
	if len(run.proc.Actions.Inspect) != 1 || run.proc.ExternalPoints.Copy.Inspect == nil {
		return run, declaration(fmt.Errorf("the procedure %s declares no inspect action with externalPoints.copy.inspect: no step acts on a copy that is not inspected right before it", run.spec.ProcedureRef.Name))
	}
	return run, nil
}

// guard has the inspect step run right before each step of an action's Job that acts on the copy: every release and
// close step, and every restore step that names a value of the copy. The step's own program then starts its tool only
// when the inspect showed, at the points' maker, the object of the copy's ID under this run's name of the copy. The
// inspect reads the copy's ID (filled by its program), $(copy.name), $(point.location) and $(source.<name>).
func guard(j *externalJob, run externalRun, location, copyName string, base externalpoints.ActionPlan) {
	inspect := run.proc.Actions.Inspect[0]
	scalars := inspectScalars(run.spec, location, copyName)
	action := j.Action
	j.Inspect = &inspect
	j.Guarded = func(step externalStep) bool {
		return action != externalpoints.ActionRestore || externalpoints.NamesCopy(externalpoints.StepPlan{Exec: step.Exec, Env: step.Env}, step.Files)
	}
	j.InspectPlan = func(i int) (any, error) {
		plan := base
		plan.Inspect, plan.Guards, plan.GuardsAction = run.proc.ExternalPoints.Copy.Inspect, fmt.Sprintf("%s-%d", action, i+1), action
		return actionPlan(externalpoints.ActionInspect, i, inspect, scalars, plan, "copy.id")
	}
}

// runKeeps are the run secrets a restore, verify or close step's own program fills: $(run.<name>) of each the
// procedure declares.
func runKeeps(run externalRun) []string {
	var keep []string
	for _, name := range run.proc.ExternalPoints.RunSecrets {
		keep = append(keep, "run."+name)
	}
	return keep
}

// allowedAddresses are the policy's copyAccess.allowedAddresses.
func allowedAddresses(spec listPolicy) []string {
	if spec.CopyAccess == nil {
		return nil
	}
	return spec.CopyAccess.AllowedAddresses
}

// copyMapping is the procedure's externalPoints.copy with the policy's allowed addresses, by which the steps' program
// judges whether the copy's access list restricts it.
func copyMapping(run externalRun) *externalpoints.CopyMapping {
	m := *run.proc.ExternalPoints.Copy
	if m.State != nil {
		state := *m.State
		state.AllowedAddresses = allowedAddresses(run.spec)
		m.State = &state
	}
	return &m
}

// restoreKeeps are the values of the copy a restore step's own program fills: $(copy.id) and the outputs of the
// copy's state, of its file and of files of their own.
func restoreKeeps(m *externalpoints.CopyMapping) []string {
	keep := []string{"copy.id"}
	if m.State != nil {
		for _, name := range slices.Concat(slices.Collect(maps.Keys(m.State.Outputs)), slices.Collect(maps.Keys(m.State.FileOutputs))) {
			keep = append(keep, "copy.outputs."+name)
		}
	}
	return keep
}

// reconcileExternal makes the next move of a Restore of an external point: a point someone else made, which restores
// as a copy at its maker. It lists the points again and takes the Restore's point from that listing, runs the
// procedure's restore steps with the policy's restore credential, refuses to verify a copy that is not shown reachable
// only privately, runs the verify steps without that credential and, for a restore test, always runs the release steps,
// also after a failure, until they succeed. A beside keeps its copy for the person, but never one that is still
// reachable publicly when the restore ends, however it ends: the procedure's close action closes it, or it is released
// like a restore test's. A copy the restore steps did not report is looked for by its name in the list action's output,
// where the procedure says how that shows copies.
//
// Every action is one Job in the platform's namespace for external points. The Restore's status.external records the
// point, the copy and the seconds it was exposed. A release names only the copy this Restore's own restore Job
// reported under the name the coordinator gave it.
func (r *Runner) reconcileExternal(ctx context.Context, restore, ds *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	uid := string(restore.GetUID())
	if status.External == nil {
		status.External = &restoreExternal{Isolation: "provider", CopyName: externalpoints.CopyName(uid)}
	}
	x := status.External
	var cause error
	if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil && c.Status == metav1.ConditionFalse {
		cause = errors.New(c.Message)
		if failure.Known(c.Reason) {
			cause = failure.Classed(failure.Class(c.Reason), cause)
		}
	} else if spec.Stop != nil {
		cause = failure.Classed(failure.Stopped, errors.New(spec.Stop.Said()))
	}
	if cause == nil && spec.Mode != api.ModeDrill && spec.Mode != api.ModeBeside {
		cause = declaration(fmt.Errorf("mode %s is not offered for external points: a restore makes a copy at their maker, as a restore test or beside the store", spec.Mode))
	}
	if r.External == nil {
		return r.endExternal(ctx, restore, spec, status, cmpErr(cause, declaration(errors.New("the coordinator has no namespace for external points (--external-points-namespace)"))))
	}
	if status.Phase == "" {
		status.Phase = api.Running
		status.outcome(metav1.ConditionUnknown, "Running", "listing the points again", restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	run, err := r.externalRun(ctx, ds)
	if spec.ChangeTest != nil {
		run.image = spec.ChangeTest.StepImage
	}
	run.image = cmp.Or(run.image, status.StepImage)
	if err == nil && status.ProcedureDigest == "" && r.External != nil {
		// what the steps run with, recorded once before the first of them starts
		status.StepImage = cmp.Or(run.image, r.External.PlatformImage)
		digest, derr := LiveContentDigest(ctx, r.Platform, run.spec.ProcedureRef.Kind, restore.GetNamespace(), run.spec.ProcedureRef.Name, status.StepImage)
		if derr != nil {
			if transient(derr) {
				return derr
			}
			r.Log.Warn("no content digest of the restore's procedure", "namespace", restore.GetNamespace(), "restore", restore.GetName(), "error", derr)
		}
		status.ProcedureDigest = digest
	}
	if err != nil {
		if classOf(err, "") != failure.InvalidDeclaration {
			return err
		}
		if x.Copy != nil && x.Released == "" && (spec.Mode == api.ModeDrill || x.Copy.Public) {
			x.Unreleased = clip("the copy cannot be released: " + err.Error())
		}
		return r.endExternal(ctx, restore, spec, status, cmpErr(cause, err))
	}
	l := r.External
	job := func(action string) string { return shortName(uid, "x-"+action) }
	if why, err := r.releaseExposed(ctx, restore, spec, &status, run, uid); err != nil {
		return err
	} else if why != "" {
		cause = cmpErr(cause, failure.Classed(failure.TargetNotIsolated, errors.New(why)))
	}
	labels := func(action string) map[string]string {
		return map[string]string{api.Key(labelExternalRestore): run.policy.GetName(), api.Key("run"): uid, api.Key("component"): "external-" + action}
	}

	// 1. the points, listed again: a Restore never restores from a listing that may be stale
	if cause == nil && x.Point == nil {
		name := job("list")
		_, state, err := r.externalJob(ctx, &status, "list", name, func() (*batch.Job, map[string]string, error) {
			return l.build(ctx, run.policy, run.spec, name, run.image)
		})
		switch {
		case err != nil && classOf(err, "") == failure.InvalidDeclaration:
			cause = err
		case err != nil:
			return err
		case state == jobPending:
			return r.saveExternal(ctx, restore, spec, status)
		case state != jobSucceeded:
			class, why, err := r.externalFailure(ctx, name)
			if err != nil {
				return err
			}
			cause = failStep(&status, "list", class, errors.New("the points could not be listed again: "+cmp.Or(why, "the list Job's steps' logs say why")), r.Now())
		default:
			listing, err := r.externalListing(ctx, name)
			if err != nil {
				cause = failStep(&status, "list", failure.ToolFailed, err, r.Now())
				break
			}
			point, err := selectPoint(listing, spec.RecoveryPointRef.ID, run.resource)
			if err != nil {
				cause = failStep(&status, "list", failure.InputMissing, err, r.Now())
				break
			}
			x.Point = &restoreExternalPoint{ID: point.ID, Created: stamp(point.Created), Location: point.Location}
			setStep(&status, "list", api.Succeeded, fmt.Sprintf("point %s of %s is listed and ready", point.ID, stamp(point.Created)), r.Now())
			// the point's further values are needed once, for the restore steps' plan
			if cause = r.startExternalRestore(ctx, &status, run, restore, point, job("restore"), labels("restore")); cause == nil {
				return r.saveExternal(ctx, restore, spec, status)
			}
		}
	}

	// 2. the restore Job, once started, is followed to its end whatever else happened: only its report names the copy
	if x.Point != nil && x.Copy == nil && stepState(status, "restore") == api.Running {
		name := job("restore")
		_, state, err := r.externalJob(ctx, &status, "restore", name, nil)
		if err != nil {
			return err
		}
		if state == jobPending {
			return r.saveExternal(ctx, restore, spec, status)
		}
		report, err := r.externalReport(ctx, name)
		if err != nil && state != jobGone && !errors.Is(err, errNoReport) {
			return err
		}
		switch {
		case state == jobGone || err != nil:
			x.Unreleased = lostCopy(fmt.Sprintf("the restore Job ended without a report (%v)", cmpErr(err, errors.New("the Job is gone"))), x.CopyName)
			cause = cmpErr(cause, failStep(&status, "restore", failure.PlatformError, errors.New(x.Unreleased), r.Now()))
		default:
			if c := report.Copy; c != nil {
				if err := externalpoints.CheckCopy(*c, x.CopyName, run.resource, x.Point.ID); err != nil {
					// what the steps reported is no copy of this run: it is never recorded, so nothing can release it
					cause = cmpErr(cause, failStep(&status, "restore", failure.InvalidDeclaration, fmt.Errorf("the restore reported no copy of this run: %w", err), r.Now()))
					report.Copy = nil
				}
			}
			if c := report.Copy; c != nil {
				x.Copy = c
				seconds := c.ExposedSeconds
				x.ExposedSeconds = &seconds
				if !c.Public {
					x.PublicSince = ""
				}
				if c.Public && !c.ShownPublic.IsZero() {
					x.ExposedSince = stamp(c.ShownPublic)
				}
			} else {
				// steps that failed or were ended say nothing of what their tool had already asked its maker for
				why := "the restore steps reported no copy"
				if f := report.Failed; f != nil {
					why = fmt.Sprintf("the restore steps reported no copy (%s failed: %s)", f.Step, f.Message)
				}
				x.Unreleased = lostCopy(why, x.CopyName)
			}
			switch {
			case report.Failed != nil:
				class := failure.ToolFailed
				if c := report.Failed.Class; failure.Declarable(c) {
					class = failure.Class(c)
				}
				cause = cmpErr(cause, failStep(&status, "restore", class, fmt.Errorf("%s failed: %s", report.Failed.Step, report.Failed.Message), r.Now()))
			case state != jobSucceeded || report.Copy == nil:
				cause = cmpErr(cause, failStep(&status, "restore", failure.ToolFailed, errors.New("the restore Job failed: its steps' logs say why"), r.Now()))
			default:
				setStep(&status, "restore", api.Succeeded, fmt.Sprintf("made the copy %s (%s)", x.Copy.Name, x.Copy.ID), r.Now())
			}
		}
	}

	// 3. the gate and the verify steps
	if cause == nil && x.Copy != nil && stepState(status, "verify") != api.Succeeded {
		if x.Copy.Public && !x.Copy.Restricted && !run.proc.ExternalPoints.AllowPublicVerify {
			cause = failStep(&status, "verify", failure.TargetNotIsolated, errors.New("the copy is not shown reachable only privately, so the verify steps did not start "+
				"(the procedure's externalPoints.copy.state.public, or allowPublicVerify to accept a public copy)"), r.Now())
		} else if len(run.proc.Actions.Verify) == 0 {
			setStep(&status, "verify", api.Succeeded, "the procedure declares no verify steps: the copy was made, nothing read it", r.Now())
		} else {
			name := job("verify")
			built, state, err := r.externalJob(ctx, &status, "verify", name, func() (*batch.Job, map[string]string, error) {
				return r.verifyJob(ctx, run, x, uid, name, labels("verify"))
			})
			switch {
			case err != nil && classOf(err, "") == failure.InvalidDeclaration:
				cause = failStep(&status, "verify", failure.InvalidDeclaration, err, r.Now())
			case err != nil:
				return err
			case state == jobPending:
				if err := r.verifyGrant(ctx, run, spec, built); err != nil {
					if classOf(err, "") != failure.InvalidDeclaration && classOf(err, "") != failure.InputMissing {
						return err
					}
					cause = failStep(&status, "verify", classOf(err, failure.InvalidDeclaration), err, r.Now())
					background := metav1.DeletePropagationBackground
					if err := ignoreGone(r.Kube.BatchV1().Jobs(l.Namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &background})); err != nil {
						return err
					}
					break
				}
				return r.saveExternal(ctx, restore, spec, status)
			case state == jobSucceeded:
				setStep(&status, "verify", api.Succeeded, "the verify steps read the copy", r.Now())
			default:
				cause = failStep(&status, "verify", failure.VerifyMismatch, errors.New("the verify steps failed on the copy: their logs say why"), r.Now())
			}
		}
	}
	if cause != nil && status.cause() != cause.Error() {
		// the outcome is recorded before the release, so a release that fails cannot hide it
		status.outcome(metav1.ConditionFalse, string(classOf(cause, failure.PlatformError)), cause.Error(), restore.GetGeneration(), r.Now())
		if err := r.saveExternal(ctx, restore, spec, status); err != nil {
			return err
		}
	}

	// 4. a copy the restore steps did not report is looked for by its name, where the list action shows copies
	if x.Copy == nil && x.PublicSince != "" && run.proc.ExternalPoints.Copies != nil && stepState(status, "restore") != api.Running {
		done, err := r.findExternal(ctx, &status, run, uid)
		if err != nil {
			return err
		}
		if !done {
			return r.saveExternal(ctx, restore, spec, status)
		}
	}

	// 5. what becomes of the copy: a restore test's always goes, also a failed restore test's; a beside's stays for the
	// person, unless it is not shown reachable only privately: then its public access is closed, or it goes too
	if x.Copy != nil && x.Released == "" {
		keep := spec.Mode == api.ModeBeside && x.ExposedRelease == ""
		if keep && x.Copy.Public {
			closed, done, err := r.closeExternal(ctx, &status, run, uid)
			if err != nil {
				return err
			}
			if !done {
				return r.saveExternal(ctx, restore, spec, status)
			}
			if keep = closed; !closed && cause == nil {
				why := "the copy was not shown reachable only privately when the restore ended, so it is released instead of kept"
				if x.Copy.Restricted {
					why = "the copy was only restricted to the policy's allowed addresses when the restore ended: a copy that is kept must be private, so it is released instead"
				}
				cause = failure.Classed(failure.TargetNotIsolated, errors.New(why))
				status.outcome(metav1.ConditionFalse, string(failure.TargetNotIsolated), cause.Error(), restore.GetGeneration(), r.Now())
			}
		}
		if !keep {
			done, err := r.releaseExternal(ctx, &status, run, uid)
			if err != nil {
				return err
			}
			if !done {
				return r.saveExternal(ctx, restore, spec, status)
			}
		}
	}
	return r.endExternal(ctx, restore, spec, status, cause)
}

// lostCopy says why a copy may exist that no report names.
func lostCopy(why, name string) string {
	return clip(fmt.Sprintf("%s, so a copy named %s may exist at the points' maker and cannot be released by its ID", why, name))
}

// findExternal looks for the copy a restore's steps did not report: it runs the list action again and takes the copy
// from the listing by the name the coordinator gave it, where the procedure says how the listing shows copies
// (externalPoints.copies). A copy it finds passes the release's guard and is then closed or released like a reported
// one. It looks every releaseRetry; a listing started lostCopySearch after the restore steps ended that holds no such
// copy shows that none was made.
func (r *Runner) findExternal(ctx context.Context, status *restoreStatus, run externalRun, uid string) (bool, error) {
	l, x := r.External, status.External
	ended := r.Now()
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == "restore" }); i >= 0 && status.Steps[i].Finished != nil {
		ended = status.Steps[i].Finished.Time
	}
	tried, _ := time.Parse(time.RFC3339, x.FindTried)
	last := x.FindAttempts > 0 && tried.Sub(ended) >= lostCopySearch
	switch stepState(*status, "find") {
	case api.Succeeded:
		return true, nil
	case api.Failed:
		// the last look found nothing: the next one starts once releaseRetry passed since it started
		if last {
			return true, nil
		}
		if r.Now().Sub(tried) < releaseRetry {
			return false, nil
		}
		x.FindAttempts++
		i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == "find" })
		status.Steps[i].State, status.Steps[i].Finished, status.Steps[i].Reason = "", nil, ""
		fallthrough
	case "":
		x.FindAttempts, x.FindTried = max(x.FindAttempts, 1), stamp(r.Now())
		last = r.Now().Sub(ended) >= lostCopySearch
	}
	name := shortName(uid, fmt.Sprintf("x-find-%d", x.FindAttempts))
	_, state, err := r.externalJob(ctx, status, "find", name, func() (*batch.Job, map[string]string, error) {
		return l.build(ctx, run.policy, run.spec, name, run.image)
	})
	switch {
	case err != nil && classOf(err, "") == failure.InvalidDeclaration:
		_ = failStep(status, "find", failure.InvalidDeclaration, err, r.Now())
		x.FindTried = stamp(ended.Add(lostCopySearch)) // a declaration that cannot list is not looked with again
		return true, nil
	case err != nil:
		return false, err
	case state == jobPending:
		return false, nil
	}
	var listing externalpoints.Listing
	if state == jobSucceeded {
		if listing, err = r.externalListing(ctx, name); err != nil && !errors.Is(err, errNoReport) && transient(err) {
			return false, err
		}
	}
	if state != jobSucceeded || err != nil {
		_ = failStep(status, "find", failure.ToolFailed, fmt.Errorf("look %d for the copy %s failed: the list Job's steps' logs say why", x.FindAttempts, x.CopyName), r.Now())
		return last, nil
	}
	found := slices.DeleteFunc(slices.Clone(listing.Copies), func(c externalpoints.ListedCopy) bool { return c.Name != x.CopyName })
	switch {
	case len(found) == 0 && !last:
		_ = failStep(status, "find", failure.InputMissing, fmt.Errorf("look %d: no copy named %s is listed yet; the next look follows", x.FindAttempts, x.CopyName), r.Now())
		return false, nil
	case len(found) == 0:
		x.Unreleased, x.PublicSince = "", ""
		setStep(status, "find", api.Succeeded, fmt.Sprintf("no copy named %s is listed %s after the restore steps ended: none was made", x.CopyName, cadence(lostCopySearch)), r.Now())
	case len(found) > 1:
		x.Unreleased = clip(fmt.Sprintf("%d copies named %s are listed at the points' maker: none is released by guesswork", len(found), x.CopyName))
		setStep(status, "find", api.Succeeded, x.Unreleased, r.Now())
	default:
		c := externalpoints.Copy{ID: found[0].ID, Name: found[0].Name, Public: found[0].Public}
		if err := externalpoints.CheckCopy(c, externalpoints.CopyName(uid), run.resource, x.Point.ID); err != nil {
			x.Unreleased = clip("the listed copy is not this run's and is never released: " + err.Error())
			setStep(status, "find", api.Succeeded, x.Unreleased, r.Now())
			return true, nil
		}
		c.Created, _ = time.Parse(time.RFC3339, x.PublicSince)
		x.Copy, x.Unreleased = &c, ""
		if !c.Public {
			x.PublicSince = ""
		}
		setStep(status, "find", api.Succeeded, fmt.Sprintf("found the copy %s (%s) in the listing", c.Name, c.ID), r.Now())
	}
	return true, nil
}

// closeExternal closes the public access of a copy that is kept: the procedure's close steps, once, with the copy's ID
// from the Restore's own record behind the release's guard. The copy counts as closed only when the file the steps
// wrote again shows it not public (externalPoints.copy.state); a procedure without a close action, steps that fail
// and a copy still shown public all leave it to the release.
func (r *Runner) closeExternal(ctx context.Context, status *restoreStatus, run externalRun, uid string) (closed, done bool, err error) {
	l, x := r.External, status.External
	switch {
	case len(run.proc.Actions.Close) == 0 || stepState(*status, "close") == api.Failed:
		return false, true, nil
	case stepState(*status, "close") == api.Succeeded:
		return !x.Copy.Public, true, nil
	}
	refuse := func(class failure.Class, err error) (bool, bool, error) {
		_ = failStep(status, "close", class, err, r.Now())
		return false, true, nil
	}
	if err := externalpoints.CheckCopy(*x.Copy, externalpoints.CopyName(uid), run.resource, x.Point.ID); err != nil {
		return refuse(failure.InvalidDeclaration, fmt.Errorf("the recorded copy is not this run's and is never closed: %w", err))
	}
	state := copyMapping(run).State
	if state == nil || state.Public == nil {
		return refuse(failure.InvalidDeclaration, errors.New("the procedure's externalPoints.copy.state names no public condition, so no close can show the copy reachable only privately"))
	}
	name := shortName(uid, "x-close")
	scalars := closeScalars(run.spec, *x.Copy, x.Point.Location)
	_, job, err := r.externalJob(ctx, status, "close", name, func() (*batch.Job, map[string]string, error) {
		if err := r.runSecretsKept(ctx, uid, run.proc.Actions.Close); err != nil {
			return nil, nil, err
		}
		base := externalpoints.ActionPlan{CopyName: x.Copy.Name, CopyID: x.Copy.ID}
		j := externalJob{
			PlatformImage: run.image, Name: name, Action: externalpoints.ActionClose, Steps: run.proc.Actions.Close, Runtime: run.proc.RuntimeRef,
			Labels:     map[string]string{api.Key(labelExternalRestore): run.policy.GetName(), api.Key("run"): uid, api.Key("component"): "external-close"},
			Credential: run.spec.Credentials.RestoreSecretRef.Name, Command: "external-step",
			Plan: func(i int, step externalStep) (any, error) {
				return actionPlan(externalpoints.ActionClose, i, step, scalars, base, runKeeps(run)...)
			},
			StepEnv:       func(step externalStep) []core.EnvVar { return runSecretEnv(uid, step) },
			ReportCommand: "external-report", Report: externalpoints.ReportPlan{State: state, CopyName: x.Copy.Name, CopyID: x.Copy.ID},
		}
		guard(&j, run, x.Point.Location, x.Copy.Name, base)
		return l.job(ctx, j)
	})
	switch {
	case err != nil && classOf(err, "") == failure.InvalidDeclaration:
		return refuse(failure.InvalidDeclaration, err)
	case err != nil:
		return false, false, err
	case job == jobPending:
		return false, false, nil
	case job != jobSucceeded:
		return refuse(failure.ToolFailed, errors.New("the close steps failed: their logs say why"))
	}
	report, err := r.externalReport(ctx, name)
	if err != nil && !errors.Is(err, errNoReport) {
		return false, false, err
	}
	if err == nil && report.Failed == nil && report.Copy != nil && report.Copy.ID == x.Copy.ID && report.Copy.Public && x.ExposedSince == "" {
		// the close steps' state shows the copy public: it is exposed since at least now
		x.ExposedSince = stamp(r.Now())
	}
	if err != nil || report.Failed != nil || report.Copy == nil || report.Copy.ID != x.Copy.ID || report.Copy.Public {
		return refuse(failure.TargetNotIsolated, errors.New("the close steps did not show the copy reachable only privately"))
	}
	now := r.Now().UTC()
	x.endExposure(now)
	x.Copy.Public, x.Copy.Restricted, x.Copy.PrivateSince = false, false, now
	for k, v := range report.Copy.Outputs {
		if x.Copy.Outputs == nil {
			x.Copy.Outputs = map[string]string{}
		}
		x.Copy.Outputs[k] = v
	}
	x.Closed, x.PublicSince, x.ExposedSince = stamp(now), "", ""
	setStep(status, "close", api.Succeeded, fmt.Sprintf("closed the public access of the copy %s (%s)", x.Copy.Name, x.Copy.ID), r.Now())
	return true, true, nil
}

// cmpErr is the first error that is one.
func cmpErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// selectPoint takes the Restore's point from a fresh listing: it must be listed, belong to the DataSet's own resource
// and be ready.
func selectPoint(listing externalpoints.Listing, id, resource string) (externalpoints.Point, error) {
	i := slices.IndexFunc(listing.Points, func(p externalpoints.Point) bool { return p.ID == id })
	switch {
	case i < 0:
		return externalpoints.Point{}, fmt.Errorf("the point %s is not listed (any more) at the points' maker", id)
	case listing.Points[i].Resource != resource:
		return externalpoints.Point{}, fmt.Errorf("the point %s is no point of this data set's store: it belongs to another resource", id)
	case !listing.Points[i].Ready:
		return externalpoints.Point{}, fmt.Errorf("the point %s is not ready to restore from", id)
	}
	return listing.Points[i], nil
}

// The states of an action's Job.
const (
	jobPending = iota
	jobSucceeded
	jobFailed
	// jobGone: the step is recorded as running and its Job no longer exists.
	jobGone
)

// externalJob moves one action's Job. It creates the Job when it does not exist and its step is not recorded as
// running yet (build nil never creates), records the step as running, and reports how the Job stands. A Job that is
// gone while its step runs is never made again: an action against the points' maker runs once per Job name.
func (r *Runner) externalJob(ctx context.Context, status *restoreStatus, step, name string, build func() (*batch.Job, map[string]string, error)) (*batch.Job, int, error) {
	jobs := r.Kube.BatchV1().Jobs(r.External.Namespace)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if stepState(*status, step) == api.Running {
			return nil, jobGone, nil
		}
		if build == nil {
			return nil, jobGone, nil
		}
		want, files, err := build()
		if err != nil {
			if transient(err) {
				return nil, jobPending, err
			}
			return nil, jobPending, declaration(err)
		}
		if job, err = r.External.start(ctx, want, files); err != nil {
			return nil, jobPending, err
		}
	} else if err != nil {
		return nil, jobPending, err
	} else if job.Spec.Suspend != nil && *job.Spec.Suspend && build != nil {
		// an earlier pass created the Job and stopped before its files: it waits for them still
		_, files, err := build()
		if err != nil {
			return nil, jobPending, err
		}
		if job, err = r.External.resume(ctx, job, files); err != nil {
			return nil, jobPending, err
		}
	}
	if stepState(*status, step) != api.Running {
		setStep(status, step, api.Running, "", r.Now())
	}
	done, ok := jobEnded(job)
	switch {
	case !done:
		return job, jobPending, nil
	case ok:
		return job, jobSucceeded, nil
	}
	return job, jobFailed, nil
}

// externalLog opens the report an action's Job printed.
func (r *Runner) externalLog(ctx context.Context, job string) (io.ReadCloser, error) {
	l := r.External
	pods, err := r.Kube.CoreV1().Pods(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, fmt.Errorf("%w: the Job's Pod is gone", errNoReport)
	}
	log, err := l.log(ctx, pods.Items[0].Name, listReportContainer)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: the Job's Pod is gone", errNoReport)
	}
	return log, err
}

// externalFailure is the class and message of a failed action Job's step that declared its failure's class in its
// container's termination message (an api.StepReport), as a list step does: its report's container never runs. It
// is ToolFailed and no message when no step's container left a class a procedure may declare.
func (r *Runner) externalFailure(ctx context.Context, job string) (failure.Class, string, error) {
	pods, err := r.Kube.CoreV1().Pods(r.External.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return "", "", err
	}
	for _, p := range pods.Items {
		for _, s := range p.Status.InitContainerStatuses {
			t := s.State.Terminated
			if t == nil || t.ExitCode == 0 || t.Message == "" {
				continue
			}
			var report api.StepReport
			if json.Unmarshal([]byte(t.Message), &report) == nil && failure.Declarable(report.Class) {
				return failure.Class(report.Class), fmt.Sprintf("%s failed: %s", s.Name, clip(report.Error)), nil
			}
		}
	}
	return failure.ToolFailed, "", nil
}

// errNoReport is an action's Job that left no report to read, now or ever.
var errNoReport = errors.New("no report")

func (r *Runner) externalListing(ctx context.Context, job string) (externalpoints.Listing, error) {
	log, err := r.externalLog(ctx, job)
	if err != nil {
		return externalpoints.Listing{}, err
	}
	defer log.Close()
	return externalpoints.ReadReport(io.LimitReader(log, maxListReport))
}

func (r *Runner) externalReport(ctx context.Context, job string) (externalpoints.RunReport, error) {
	log, err := r.externalLog(ctx, job)
	if err != nil {
		return externalpoints.RunReport{}, err
	}
	defer log.Close()
	report, err := externalpoints.ReadRunReport(io.LimitReader(log, maxListReport))
	if err != nil {
		// a report cut short never becomes whole
		return report, fmt.Errorf("%w: %w", errNoReport, err)
	}
	return report, nil
}

// allowedScalar names the policy's allowed addresses for the copy, comma-joined, or one argument each where an
// argument is nothing else.
const allowedScalar = "copy.allowedAddresses"

var scalar = regexp.MustCompile(`\$\(([^)]*)\)`)

// expandScalars replaces every $(name) of a value with the scalar of that name. A name in keep, or below a keep that
// ends with a dot, stays as it is, for the step's own program to fill; any other name the action was not given is an error, so a step never starts with a
// value that is not its own.
func expandScalars(value, action string, scalars map[string]string, keep ...string) (string, error) {
	var unknown string
	out := scalar.ReplaceAllStringFunc(value, func(m string) string {
		name := scalar.FindStringSubmatch(m)[1]
		if v, ok := scalars[name]; ok {
			return v
		}
		if !slices.ContainsFunc(keep, func(k string) bool { return k == name || (strings.HasSuffix(k, ".") && strings.HasPrefix(name, k)) }) {
			unknown = name
		}
		return m
	})
	if unknown != "" {
		return "", fmt.Errorf("a %s step reads no $(%s)", action, unknown)
	}
	return out, nil
}

// actionPlan is the plan of one step of a restore, verify or release action, with the scalars the action is given.
func actionPlan(action string, i int, step externalStep, scalars map[string]string, plan externalpoints.ActionPlan, keep ...string) (any, error) {
	plan.Action, plan.Step = action, fmt.Sprintf("%s-%d", action, i+1)
	plan.Stdout, plan.Env = step.Stdout.File, map[string]string{}
	if err := failure.CheckDeclared(step.Failures); err != nil {
		return nil, fmt.Errorf("%s step %d: %w", action, i+1, err)
	}
	plan.Failures = step.Failures
	if m := externalpoints.ArgumentRunSecret(step.Exec); m != "" {
		// the system's process list and a crash's dump show a process's arguments
		return nil, fmt.Errorf("%s step %d names %s in an argument: a run secret reaches a tool only through its environment", action, i+1, m)
	}
	if f := step.ForEach; f != nil {
		if action != externalpoints.ActionRestore && action != externalpoints.ActionClose {
			return nil, fmt.Errorf("a %s step runs for no list", action)
		}
		// each item's fields are the step's program's to fill
		plan.ForEach, keep = f, append(slices.Clone(keep), "each."+f.As+".")
	}
	for _, arg := range step.Exec {
		if list, ok := scalars[allowedScalar]; ok && arg == "$("+allowedScalar+")" {
			// the allowed addresses as an argument of their own: one argument each, as a tool takes a list
			if list != "" {
				plan.Exec = append(plan.Exec, strings.Split(list, ",")...)
			}
			continue
		}
		v, err := expandScalars(arg, action, scalars, keep...)
		if err != nil {
			return nil, err
		}
		plan.Exec = append(plan.Exec, v)
	}
	for k, value := range step.Env {
		v, err := expandScalars(value, action, scalars, keep...)
		if err != nil {
			return nil, err
		}
		plan.Env[k] = v
	}
	if len(step.Files) > 0 {
		// a file holds values of the copy alone: a run secret or an item's field is the arguments' and environment's
		fileKeep := slices.DeleteFunc(slices.Clone(keep), func(k string) bool { return strings.HasPrefix(k, "run.") || strings.HasPrefix(k, "each.") })
		plan.Files = map[string]string{}
		for _, path := range slices.Sorted(maps.Keys(step.Files)) {
			v, err := expandScalars(step.Files[path], action, scalars, fileKeep...)
			if err != nil {
				return nil, fmt.Errorf("the file %s of %s step %d: %w", path, action, i+1, err)
			}
			plan.Files[path] = v
		}
	}
	// only a step whose action keeps $(run.<name>) for its program gets here naming one
	plan.RunSecrets = externalpoints.NamesRunSecrets(step.Env)
	return plan, nil
}

func sourceScalars(source map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range source {
		out["source."+k] = v
	}
	return out
}

// copyScalars are what the verify and release steps read of the copy; nothing of the point or the store.
// restoreScalars are the values a restore step reads: the policy's source, the point, the store's resource, the
// copy's name and the allowed addresses.
func restoreScalars(spec listPolicy, point externalpoints.Point, resource, copyName string) map[string]string {
	scalars := sourceScalars(spec.Source)
	scalars["point.id"], scalars["point.location"], scalars["resource.id"], scalars["copy.name"] = point.ID, point.Location, resource, copyName
	for k, v := range point.Outputs {
		scalars["point.outputs."+k] = v
	}
	scalars[allowedScalar] = strings.Join(allowedAddresses(spec), ",")
	return scalars
}

// inspectScalars are the values an inspect step reads: the policy's source, the point's location and the copy's name.
func inspectScalars(spec listPolicy, location, copyName string) map[string]string {
	scalars := sourceScalars(spec.Source)
	scalars["point.location"], scalars["copy.name"] = location, copyName
	return scalars
}

// closeScalars are the values a close step reads: the copy's, the point's location and the allowed addresses.
func closeScalars(spec listPolicy, c externalpoints.Copy, location string) map[string]string {
	scalars := copyScalars(spec.Source, c)
	scalars["point.location"], scalars[allowedScalar] = location, strings.Join(allowedAddresses(spec), ",")
	return scalars
}

// releaseScalars are the values a release step reads: the copy's and the point's location.
func releaseScalars(spec listPolicy, c externalpoints.Copy, location string) map[string]string {
	scalars := copyScalars(spec.Source, c)
	scalars["point.location"] = location
	return scalars
}

// verifyPlan is what a verify step runs; a verify step of external points binds the store alone.
func verifyPlan(i int, step externalStep, scalars map[string]string, base externalpoints.ActionPlan, keep []string) (any, error) {
	if step.Bind != "" && step.Bind != "store" {
		return nil, fmt.Errorf("verify step %d binds %s: a verify step of external points binds the store alone", i+1, step.Bind)
	}
	return actionPlan(externalpoints.ActionVerify, i, step, scalars, base, keep...)
}

func copyScalars(source map[string]string, c externalpoints.Copy) map[string]string {
	out := sourceScalars(source)
	out["copy.id"], out["copy.name"] = c.ID, c.Name
	for k, v := range c.Outputs {
		out["copy.outputs."+k] = v
	}
	return out
}

// startExternalRestore starts the restore Job for the listed point, unless the policy's restore credential is missing
// or older than the policy lets it grow: a credential that could delete a store is meant to be minted for the run.
func (r *Runner) startExternalRestore(ctx context.Context, status *restoreStatus, run externalRun, restore *unstructured.Unstructured, point externalpoints.Point, name string, labels map[string]string) error {
	l, x := r.External, status.External
	age, err := l.credentialAge(ctx, run.spec)
	if err != nil {
		return failStep(status, "restore", failure.InputMissing, fmt.Errorf("the restore did not start: %w", err), r.Now())
	}
	if limit := restoreMaxAge(run.spec); age > limit {
		return failStep(status, "restore", failure.InputMissing, fmt.Errorf("the restore did not start: the restore credential %s has not changed for %s, longer than the policy's restoreMaxAge %s; "+
			"it is meant to be minted for each run", run.spec.Credentials.RestoreSecretRef.Name, age.Round(time.Minute), limit), r.Now())
	}
	x.CredentialAgeSeconds = int64(age / time.Second)
	if err := r.mintRunSecrets(ctx, run, restore); err != nil {
		if classOf(err, "") == failure.InvalidDeclaration {
			return failStep(status, "restore", failure.InvalidDeclaration, err, r.Now())
		}
		// the next pass lists again and mints them
		status.External.Point = nil
		return nil
	}
	uid := string(restore.GetUID())
	scalars := restoreScalars(run.spec, point, run.resource, x.CopyName)
	timeout := int(l.Deadline / time.Second)
	mapping := copyMapping(run)
	base := externalpoints.ActionPlan{Copy: mapping, CopyName: x.CopyName, TimeoutSeconds: timeout}
	_, _, err = r.externalJob(ctx, status, "restore", name, func() (*batch.Job, map[string]string, error) {
		j := externalJob{
			PlatformImage: run.image, Name: name, Labels: labels, Action: externalpoints.ActionRestore, Steps: run.proc.Actions.Restore, Runtime: run.proc.RuntimeRef,
			Credential: run.spec.Credentials.RestoreSecretRef.Name, Command: "external-step",
			Plan: func(i int, step externalStep) (any, error) {
				return actionPlan(externalpoints.ActionRestore, i, step, scalars, base, append(restoreKeeps(run.proc.ExternalPoints.Copy), runKeeps(run)...)...)
			},
			StepEnv: func(step externalStep) []core.EnvVar { return runSecretEnv(uid, step) },
			// every step is ended after its own time, within the Job's, so a step that hangs still leaves a report
			ReportCommand: "external-report", Report: externalpoints.ReportPlan{Copy: mapping, CopyName: x.CopyName},
			After: holdAfterRestricting(cmp.Or(run.image, l.PlatformImage), mapping, x.CopyName),
		}
		guard(&j, run, point.Location, x.CopyName, base)
		return l.job(ctx, j)
	})
	if err != nil {
		if classOf(err, "") == failure.InvalidDeclaration {
			return failStep(status, "restore", failure.InvalidDeclaration, err, r.Now())
		}
		// the next pass lists again and starts the Job
		status.External.Point = nil
		return nil
	}
	// from here on a copy may exist at the points' maker, and nothing has shown it private
	x.PublicSince = stamp(r.Now())
	return nil
}

// restoreMaxAge is how old the policy lets its restore credential grow.
func restoreMaxAge(spec listPolicy) time.Duration {
	if c := spec.Credentials; c != nil && c.RestoreMaxAge != "" {
		if d, err := api.ParseCadence(c.RestoreMaxAge); err == nil {
			return d
		}
	}
	return DefaultRestoreMaxAge
}

// credentialAge is the time since the policy's restore credential last changed: since the newest of its creation and
// the writes its metadata records. The coordinator reads the Secret's metadata for it, never its keys.
func (l *Lister) credentialAge(ctx context.Context, spec listPolicy) (time.Duration, error) {
	name := spec.Credentials.RestoreSecretRef.Name
	secret, err := l.Kube.CoreV1().Secrets(l.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, fmt.Errorf("the restore credential %s does not exist in %s", name, l.Namespace)
	}
	if err != nil {
		return 0, err
	}
	return max(l.Now().Sub(secretChanged(secret)), 0), nil
}

// secretChanged is when a Secret last changed: the newest of its creation and the writes its metadata records.
func secretChanged(secret *core.Secret) time.Time {
	changed := secret.CreationTimestamp.Time
	for _, f := range secret.ManagedFields {
		if f.Time != nil && f.Time.After(changed) {
			changed = f.Time.Time
		}
	}
	return changed
}

// verifyJob is the Job of the verify steps: without any credential of the points' maker, and for a step that binds
// the store with the store's own credential as the binding's format places it.
func (r *Runner) verifyJob(ctx context.Context, run externalRun, x *restoreExternal, uid, name string, labels map[string]string) (*batch.Job, map[string]string, error) {
	l := r.External
	scalars := copyScalars(run.spec.Source, *x.Copy)
	var format Format
	if slices.ContainsFunc(run.proc.Actions.Verify, func(s externalStep) bool { return s.Bind != "" }) {
		var err error
		if _, format, _, err = r.verifyBinding(ctx, run, ""); err != nil {
			return nil, nil, err
		}
	}
	if err := r.runSecretsKept(ctx, uid, run.proc.Actions.Verify); err != nil {
		return nil, nil, err
	}
	no := false
	return l.job(ctx, externalJob{
		PlatformImage: run.image, Name: name, Labels: labels, Action: externalpoints.ActionVerify, Steps: run.proc.Actions.Verify, Runtime: run.proc.RuntimeRef, Command: "external-step",
		Plan: func(i int, step externalStep) (any, error) {
			return verifyPlan(i, step, scalars, externalpoints.ActionPlan{CopyName: x.Copy.Name, CopyID: x.Copy.ID}, runKeeps(run))
		},
		StepEnv: func(step externalStep) []core.EnvVar {
			env := runSecretEnv(uid, step)
			if step.Bind == "" {
				return env
			}
			for _, variable := range slices.Sorted(maps.Keys(format.Env)) {
				env = append(env, core.EnvVar{Name: variable, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
					LocalObjectReference: core.LocalObjectReference{Name: name + "-grant"}, Key: format.Env[variable], Optional: &no}}})
			}
			return env
		},
		ReportCommand: "external-report", Report: externalpoints.ReportPlan{},
	})
}

// verifyBinding resolves the procedure's verifyBinding against the DataSet's store: what the grant gives of the
// store's Secret, and the format that places it. Only Secret keys cross into the namespace for external points.
func (r *Runner) verifyBinding(ctx context.Context, run externalRun, subjectUID types.UID) (Granted, Format, *unstructured.Unstructured, error) {
	b := run.proc.ExternalPoints.VerifyBinding
	if run.subject.Name == "" {
		return Granted{}, Format{}, nil, declaration(errors.New("a verify step binds the store, but no Kubernetes object stands for this data set's resource: read the copy with a run secret instead"))
	}
	if b == nil {
		return Granted{}, Format{}, nil, declaration(errors.New("a verify step binds the store, but the procedure names no externalPoints.verifyBinding"))
	}
	g, f, err := r.bindingResources(ctx, b.GrantRef, b.ConfigRef)
	if err != nil {
		if transient(err) {
			return Granted{}, f, nil, err
		}
		return Granted{}, f, nil, declaration(err)
	}
	if len(f.FilePaths) != 0 || f.TokenPath != "" || f.VolumePath != "" {
		return Granted{}, f, nil, declaration(fmt.Errorf("binding format %s places files, a token or a volume: a verify step of external points gets Secret keys as its environment alone", b.ConfigRef))
	}
	if subjectUID == "" {
		return Granted{}, f, nil, nil
	}
	store, err := r.Registrations.BindingSource(ctx, run.namespace, run.subject.APIVersion, run.subject.Kind, run.subject.Name, subjectUID)
	if err != nil {
		return Granted{}, f, nil, err
	}
	granted, err := g.Resolve(run.namespace, store)
	if err != nil {
		return granted, f, store, declaration(err)
	}
	if granted.Secret == "" || len(granted.Files) != 0 || granted.Token != nil || granted.APIToken != nil || granted.Claim != "" {
		return granted, f, store, declaration(fmt.Errorf("grant %s gives more than keys of the store's Secret: a verify step of external points gets those alone", b.GrantRef))
	}
	if err := f.Check(granted); err != nil {
		return granted, f, store, declaration(err)
	}
	return granted, f, store, nil
}

// verifyGrant copies the store's granted Secret keys into the namespace for external points for the verify Job, which
// owns the copy: it ends with the Job, and a copy that is not the Job's refuses the step.
func (r *Runner) verifyGrant(ctx context.Context, run externalRun, spec restoreSpec, job *batch.Job) error {
	if job == nil || !slices.ContainsFunc(run.proc.Actions.Verify, func(s externalStep) bool { return s.Bind != "" }) {
		return nil
	}
	b := run.proc.ExternalPoints.VerifyBinding
	_, err := ensureJobOwned(ctx, r.Kube.CoreV1().Secrets(r.External.Namespace), job.Name+"-grant", job, func() (*core.Secret, error) {
		granted, _, store, err := r.verifyBinding(ctx, run, types.UID(spec.Authorization.SubjectUID))
		if err != nil {
			return nil, err
		}
		data, _, err := grantedData(granted, func(name string) (map[string][]byte, error) {
			s, err := r.Kube.CoreV1().Secrets(granted.Namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			return s.Data, nil
		}, nil)
		if err != nil {
			return nil, err
		}
		return GrantSecret(r.External.Namespace, data, GrantIdentity{Name: job.Name + "-grant", JobName: job.Name, JobUID: job.UID,
			SourceUID: store.GetUID(), GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}), nil
	})
	return err
}

// releaseExternal removes a copy, a restore test's or one that may not be kept: one Job per attempt, a new one at most
// every releaseRetry until one succeeds. Its steps are given the copy's ID from the Restore's own record, which only
// this Restore's restore Job wrote after the copy passed the guard, and nothing of the point or the store but the
// point's location.
func (r *Runner) releaseExternal(ctx context.Context, status *restoreStatus, run externalRun, uid string) (bool, error) {
	l, x := r.External, status.External
	if err := externalpoints.CheckCopy(*x.Copy, externalpoints.CopyName(uid), run.resource, x.Point.ID); err != nil {
		x.Unreleased = clip("the recorded copy is not this run's and is never released: " + err.Error())
		return true, nil
	}
	attempt := max(x.ReleaseAttempts, 1)
	name := shortName(uid, fmt.Sprintf("x-release-%d", attempt))
	scalars := releaseScalars(run.spec, *x.Copy, x.Point.Location)
	build := func() (*batch.Job, map[string]string, error) {
		base := externalpoints.ActionPlan{CopyName: x.Copy.Name, CopyID: x.Copy.ID}
		j := externalJob{
			PlatformImage: run.image, Name: name, Action: externalpoints.ActionRelease, Steps: run.proc.Actions.Release, Runtime: run.proc.RuntimeRef,
			Labels:     map[string]string{api.Key(labelExternalRestore): run.policy.GetName(), api.Key("run"): uid, api.Key("component"): "external-release"},
			Credential: run.spec.Credentials.RestoreSecretRef.Name, Command: "external-step",
			Plan: func(i int, step externalStep) (any, error) {
				return actionPlan(externalpoints.ActionRelease, i, step, scalars, base)
			},
			ReportCommand: "external-report", Report: externalpoints.ReportPlan{},
		}
		guard(&j, run, x.Point.Location, x.Copy.Name, base)
		return l.job(ctx, j)
	}
	if stepState(*status, "release") == api.Failed {
		// the last attempt failed: a copy the list action no longer shows is gone, such as one a person deleted or one
		// whose inspect finds no object any more
		if run.proc.ExternalPoints.Copies != nil {
			gone, done, err := r.goneExternal(ctx, run, uid, x)
			if err != nil || !done {
				return false, err
			}
			if gone {
				x.endExposure(r.Now())
				x.Released, x.Unreleased, x.PublicSince = stamp(r.Now()), "", ""
				setStep(status, "release", api.Succeeded, fmt.Sprintf("the points' maker no longer lists the copy %s (%s): it is gone", x.Copy.Name, x.Copy.ID), r.Now())
				return true, nil
			}
		}
		// the next one starts once the retry time passed since it started: a minute for a copy that may be public
		retry := releaseRetry
		if x.Copy.Public {
			retry = publicReleaseRetry
		}
		tried, _ := time.Parse(time.RFC3339, x.ReleaseTried)
		if r.Now().Sub(tried) < retry {
			return false, nil
		}
		attempt++
		name = shortName(uid, fmt.Sprintf("x-release-%d", attempt))
		i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == "release" })
		status.Steps[i].State, status.Steps[i].Finished, status.Steps[i].Reason = "", nil, ""
	}
	if stepState(*status, "release") == "" {
		x.ReleaseAttempts, x.ReleaseTried = attempt, stamp(r.Now())
	}
	_, state, err := r.externalJob(ctx, status, "release", name, build)
	switch {
	case err != nil && classOf(err, "") == failure.InvalidDeclaration:
		x.Unreleased = clip("the copy cannot be released: " + err.Error())
		_ = failStep(status, "release", failure.InvalidDeclaration, err, r.Now())
		return false, nil
	case err != nil:
		return false, err
	case state == jobPending:
		return false, nil
	case state == jobSucceeded:
		x.endExposure(r.Now())
		x.Released, x.Unreleased, x.PublicSince = stamp(r.Now()), "", ""
		setStep(status, "release", api.Succeeded, fmt.Sprintf("removed the copy %s (%s)", x.Copy.Name, x.Copy.ID), r.Now())
		return true, nil
	}
	x.Unreleased = clip(fmt.Sprintf("release attempt %d of the copy %s (%s) failed: its steps' logs say why; the next attempt follows", attempt, x.Copy.Name, x.Copy.ID))
	_ = failStep(status, "release", failure.ToolFailed, errors.New(x.Unreleased), r.Now())
	return false, nil
}

// goneExternal looks, after a release attempt failed, whether the list action's output still shows the copy: one list
// Job per attempt, started after the attempt ended. A listing that holds no copy of the copy's name shows it gone; a
// listing that fails, or holds it, leaves it to the next release attempt.
func (r *Runner) goneExternal(ctx context.Context, run externalRun, uid string, x *restoreExternal) (gone, done bool, err error) {
	l := r.External
	name := shortName(uid, fmt.Sprintf("x-gone-%d", max(x.ReleaseAttempts, 1)))
	jobs := r.Kube.BatchV1().Jobs(l.Namespace)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		want, files, err := l.build(ctx, run.policy, run.spec, name, run.image)
		if err != nil {
			if transient(err) {
				return false, false, err
			}
			return false, true, nil // a list action that cannot run shows nothing gone
		}
		if want.Labels == nil {
			want.Labels = map[string]string{}
		}
		want.Labels[api.Key("run")] = uid
		_, err = l.start(ctx, want, files)
		return false, false, err
	}
	if err != nil {
		return false, false, err
	}
	ended, ok := jobEnded(job)
	switch {
	case !ended:
		return false, false, nil
	case !ok:
		return false, true, nil
	}
	listing, err := r.externalListing(ctx, name)
	if err != nil {
		if errors.Is(err, errNoReport) || !transient(err) {
			return false, true, nil
		}
		return false, false, err
	}
	return !slices.ContainsFunc(listing.Copies, func(c externalpoints.ListedCopy) bool { return c.Name == x.Copy.Name }), true, nil
}

// saveExternal stores the Restore's status when a move changed it. What it says of the copy goes into the data set's
// ledger in the journal first (trackCopy): that is what still says that a copy may exist once the Restore is deleted.
func (r *Runner) saveExternal(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	var before restoreStatus
	if err := api.Decode(restore.Object, &before, "status"); err != nil {
		return err
	}
	was, err := json.Marshal(before)
	if err != nil {
		return err
	}
	now, err := json.Marshal(status)
	if err != nil {
		return err
	}
	if bytes.Equal(was, now) {
		return nil
	}
	if err := r.trackCopy(ctx, restore, spec, status); err != nil {
		return err
	}
	return r.writeRestore(ctx, restore, status)
}

// endExternal records the Restore's outcome and what it leaves at the points' maker.
func (r *Runner) endExternal(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus, cause error) error {
	x := status.External
	left := ""
	switch {
	case x.Unreleased != "":
		left = " " + x.Unreleased
	case x.Copy != nil && x.Released == "":
		left = fmt.Sprintf(" The copy %s (%s) stays at the points' maker until a person removes it there", x.Copy.Name, x.Copy.ID)
		if x.Copy.Public {
			left += "; it is not shown reachable only privately"
		}
		if x.Closed != "" {
			left += "; its public access was closed when the restore ended"
		}
		left += "."
	case x.Copy != nil:
		left = " The copy was removed."
	}
	exposed := ""
	if x.ExposedSeconds != nil {
		exposed = fmt.Sprintf(" Its steps showed it admitting addresses beyond the allowed ones for %d seconds.", *x.ExposedSeconds)
	}
	switch {
	case failure.ClassOf(cause) == failure.Stopped:
		status.Phase = api.RunStopped
		status.outcome(metav1.ConditionFalse, string(failure.Stopped), cause.Error(), restore.GetGeneration(), r.Now())
		stopRunningSteps(&status, cause, r.Now())
	case cause != nil:
		status.Phase = api.Failed
		status.outcome(metav1.ConditionFalse, string(classOf(cause, failure.PlatformError)), cause.Error(), restore.GetGeneration(), r.Now())
		stopRunningSteps(&status, cause, r.Now())
	case spec.Mode == api.ModeBeside:
		status.Phase = api.Succeeded
		status.outcome(metav1.ConditionTrue, "Restored", clip(fmt.Sprintf("restored the external point %s as a copy at its maker and read it there.%s%s Its isolation is its maker's; "+
			"an external point has no capture to compare the copy with.", x.Point.ID, left, exposed)), restore.GetGeneration(), r.Now())
	default:
		status.Phase = api.Succeeded
		status.outcome(metav1.ConditionTrue, "Verified", clip(fmt.Sprintf("restored the external point %s as a copy at its maker and read it there.%s%s Its isolation is its maker's; "+
			"an external point has no capture to compare the copy with.", x.Point.ID, left, exposed)), restore.GetGeneration(), r.Now())
	}
	if cause != nil && left != "" {
		if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil && !strings.Contains(c.Message, strings.TrimSpace(left)) {
			c.Message = clip(c.Message + left)
		}
	}
	// the run secrets go with the run: nothing reads them after its last step
	if r.External != nil {
		if err := r.dropRunSecrets(ctx, string(restore.GetUID())); err != nil {
			return err
		}
	}
	// the copy's entry and the record first: a Restore that says it ended has both in the journal
	if err := r.trackCopy(ctx, restore, spec, status); err != nil {
		return err
	}
	if err := r.recordRestore(ctx, restore, spec, status); err != nil {
		return err
	}
	return r.writeRestore(ctx, restore, status)
}

// releaseExposedDefault is how long the policy's listing may show a copy exposed before its release starts, unless
// the policy says otherwise (copyAccess.releaseExposedAfter).
const releaseExposedDefault = time.Minute

func releaseExposedAfter(spec listPolicy) time.Duration {
	if spec.CopyAccess != nil {
		if d, err := time.ParseDuration(spec.CopyAccess.ReleaseExposedAfter); err == nil && d > 0 {
			return d
		}
	}
	return releaseExposedDefault
}

// releaseExposed ends a restore whose copy the policy's listing has shown admitting addresses beyond the allowed ones
// for longer than the policy allows, whatever its steps report: it stops the restore's running Jobs, takes the copy
// from the listing where no report named it yet, and leaves the copy to the release, which starts at once. It says
// why, once it ended the restore so; a restore it ended stays ended. A copy whose release has started is left to that
// release: a maker may show no access list for a copy it is deleting, so a listing then counts it exposed, and ending
// the restore would only start the release that already runs, whose end this pass may not have recorded yet. The
// listing's stretch still counts for the exposure metric until the copy is released.
func (r *Runner) releaseExposed(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status *restoreStatus, run externalRun, uid string) (string, error) {
	x := status.External
	if x.ExposedRelease != "" || x.Released != "" || stepState(*status, "release") != "" || spec.DataSetRef.Name == "" {
		return "", nil
	}
	// a listing that ended since the lister's last pass is evidence too: it is recorded before the judgement reads
	// the ledger, so a copy it shows restricted is never ended for a stretch it already closed
	if _, err := r.External.recordEnded(ctx, run.policy); err != nil {
		return "", err
	}
	copies, err := ExternalCopies(ctx, r.Kube, r.Journal, restore.GetNamespace(), spec.DataSetRef.Name)
	if err != nil {
		return "", err
	}
	i := slices.IndexFunc(copies, func(c ExternalCopy) bool { return c.UID == uid })
	if i < 0 {
		return "", nil
	}
	entry := copies[i]
	since, err := time.Parse(time.RFC3339, entry.ObservedExposedSince)
	limit := releaseExposedAfter(run.spec)
	if err != nil || r.Now().Sub(since) <= limit {
		return "", nil
	}
	why := fmt.Sprintf("the policy's listing has shown the copy %s admitting addresses beyond the allowed ones since %s, longer than %s: "+
		"the coordinator ended the restore and releases the copy", x.CopyName, entry.ObservedExposedSince, cadenceOrSeconds(limit))
	background := metav1.DeletePropagationBackground
	for _, action := range []string{"restore", "verify", "close"} {
		if stepState(*status, action) != api.Running {
			continue
		}
		if err := ignoreGone(r.Kube.BatchV1().Jobs(r.External.Namespace).Delete(ctx, shortName(uid, "x-"+action), metav1.DeleteOptions{PropagationPolicy: &background})); err != nil {
			return "", err
		}
		_ = failStep(status, action, failure.TargetNotIsolated, errors.New(why), r.Now())
	}
	x.ExposedRelease = stamp(r.Now())
	if x.ExposedSince == "" {
		// the listing's stretch counts from its start, or from the end of the steps' newest stretch where that is
		// later: the time both saw the copy exposed counts once
		x.ExposedSince = entry.ObservedExposedSince
		if x.Copy != nil && x.Copy.ExposedUntil.After(since) {
			x.ExposedSince = stamp(x.Copy.ExposedUntil)
		}
	}
	if x.Copy == nil && entry.ObservedID != "" {
		pointID := ""
		if x.Point != nil {
			pointID = x.Point.ID
		}
		c := externalpoints.Copy{ID: entry.ObservedID, Name: x.CopyName, Public: true}
		if err := externalpoints.CheckCopy(c, externalpoints.CopyName(uid), run.resource, pointID); err != nil {
			x.Unreleased = clip("the listed copy is not this run's and is never released: " + err.Error())
		} else {
			c.Created, _ = time.Parse(time.RFC3339, x.PublicSince)
			x.Copy, x.Unreleased = &c, ""
		}
	}
	return why, nil
}

// cadenceOrSeconds writes a duration as a cadence, or in seconds below a minute.
func cadenceOrSeconds(d time.Duration) string {
	if c := cadence(d); c != "" && d%time.Minute == 0 {
		return c
	}
	return fmt.Sprintf("%ds", int64(d/time.Second))
}
