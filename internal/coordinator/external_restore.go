package coordinator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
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
	"k8s.io/client-go/kubernetes"
)

const (
	// DefaultRestoreMaxAge is how old a policy's restore credential may grow unless the policy says (restoreMaxAge).
	DefaultRestoreMaxAge = 2 * time.Hour
	// releaseRetry is the least time between two attempts to release a copy.
	releaseRetry = 10 * time.Minute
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
	Copy           *externalpoints.Copy `json:"copy,omitempty"`
	ExposedSeconds *int64               `json:"exposedSeconds,omitempty"`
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
	return run, nil
}

// reconcileExternal makes the next move of a Restore of an external point: a point someone else made, which restores
// as a copy at its maker. It lists the points again and takes the Restore's point from that listing, runs the
// procedure's restore steps with the policy's restore credential, refuses to verify a copy that is not shown reachable
// only privately, runs the verify steps without that credential and, for a drill, always runs the release steps, also
// after a failure, until they succeed. A beside keeps its copy for the person.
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
		cause = declaration(fmt.Errorf("mode %s is not offered for external points: a restore makes a copy at their maker, as a drill or beside the store", spec.Mode))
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
	if err != nil {
		if classOf(err, "") != failure.InvalidDeclaration {
			return err
		}
		if x.Copy != nil && x.Released == "" && spec.Mode == api.ModeDrill {
			x.Unreleased = clip("the copy cannot be released: " + err.Error())
		}
		return r.endExternal(ctx, restore, spec, status, cmpErr(cause, err))
	}
	l := r.External
	job := func(action string) string { return shortName(uid, "x-"+action) }
	labels := func(action string) map[string]string {
		return map[string]string{api.Key(labelExternalRestore): run.policy.GetName(), api.Key("run"): uid, api.Key("component"): "external-" + action}
	}

	// 1. the points, listed again: a Restore never restores from a listing that may be stale
	if cause == nil && x.Point == nil {
		name := job("list")
		_, state, err := r.externalJob(ctx, &status, "list", name, func() (*batch.Job, error) { return l.build(ctx, run.policy, run.spec, name) })
		switch {
		case err != nil && classOf(err, "") == failure.InvalidDeclaration:
			cause = err
		case err != nil:
			return err
		case state == jobPending:
			return r.writeExternal(ctx, restore, status)
		case state != jobSucceeded:
			cause = failStep(&status, "list", failure.ToolFailed, errors.New("the points could not be listed again: the list Job's steps' logs say why"), r.Now())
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
			if cause = r.startExternalRestore(ctx, &status, run, point, job("restore"), labels("restore")); cause == nil {
				return r.writeExternal(ctx, restore, status)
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
			return r.writeExternal(ctx, restore, status)
		}
		report, err := r.externalReport(ctx, name)
		if err != nil && state != jobGone && !errors.Is(err, errNoReport) {
			return err
		}
		switch {
		case state == jobGone || err != nil:
			x.Unreleased = clip(fmt.Sprintf("the restore Job ended without a report (%v), so a copy named %s may exist at the points' maker and cannot be released by its ID", cmpErr(err, errors.New("the Job is gone")), x.CopyName))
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
				if !c.Public && !c.Created.IsZero() && !c.PrivateSince.IsZero() {
					seconds := int64(c.PrivateSince.Sub(c.Created) / time.Second)
					x.ExposedSeconds = &seconds
				}
			}
			switch {
			case report.Failed != nil:
				cause = cmpErr(cause, failStep(&status, "restore", failure.ToolFailed, fmt.Errorf("%s failed: %s", report.Failed.Step, report.Failed.Message), r.Now()))
			case state != jobSucceeded || report.Copy == nil:
				cause = cmpErr(cause, failStep(&status, "restore", failure.ToolFailed, errors.New("the restore Job failed: its steps' logs say why"), r.Now()))
			default:
				setStep(&status, "restore", api.Succeeded, fmt.Sprintf("made the copy %s (%s)", x.Copy.Name, x.Copy.ID), r.Now())
			}
		}
	}

	// 3. the gate and the verify steps
	if cause == nil && x.Copy != nil && stepState(status, "verify") != api.Succeeded {
		if x.Copy.Public && !run.proc.ExternalPoints.AllowPublicVerify {
			cause = failStep(&status, "verify", failure.TargetNotIsolated, errors.New("the copy is not shown reachable only privately, so the verify steps did not start "+
				"(the procedure's externalPoints.copy.state.public, or allowPublicVerify to accept a public copy)"), r.Now())
		} else if len(run.proc.Actions.Verify) == 0 {
			setStep(&status, "verify", api.Succeeded, "the procedure declares no verify steps: the copy was made, nothing read it", r.Now())
		} else {
			name := job("verify")
			built, state, err := r.externalJob(ctx, &status, "verify", name, func() (*batch.Job, error) { return r.verifyJob(ctx, run, x, name, labels("verify")) })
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
				return r.writeExternal(ctx, restore, status)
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
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}

	// 4. the release: a drill's copy always goes, also a failed drill's; a beside's stays for the person
	if spec.Mode == api.ModeDrill && x.Copy != nil && x.Released == "" {
		done, err := r.releaseExternal(ctx, &status, run, uid)
		if err != nil {
			return err
		}
		if !done {
			return r.writeExternal(ctx, restore, status)
		}
	}
	return r.endExternal(ctx, restore, spec, status, cause)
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
func (r *Runner) externalJob(ctx context.Context, status *restoreStatus, step, name string, build func() (*batch.Job, error)) (*batch.Job, int, error) {
	jobs := r.Kube.BatchV1().Jobs(r.External.Namespace)
	job, err := jobs.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if stepState(*status, step) == api.Running {
			return nil, jobGone, nil
		}
		if build == nil {
			return nil, jobGone, nil
		}
		want, err := build()
		if err != nil {
			if transient(err) {
				return nil, jobPending, err
			}
			return nil, jobPending, declaration(err)
		}
		if job, err = jobs.Create(ctx, want, metav1.CreateOptions{}); err != nil {
			return nil, jobPending, err
		}
	} else if err != nil {
		return nil, jobPending, err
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

var scalar = regexp.MustCompile(`\$\(([^)]*)\)`)

// expandScalars replaces every $(name) of a value with the scalar of that name. A name in keep stays as it is, for the
// step's own program to fill; any other name the action was not given is an error, so a step never starts with a
// value that is not its own.
func expandScalars(value, action string, scalars map[string]string, keep ...string) (string, error) {
	var unknown string
	out := scalar.ReplaceAllStringFunc(value, func(m string) string {
		name := scalar.FindStringSubmatch(m)[1]
		if v, ok := scalars[name]; ok {
			return v
		}
		if !slices.Contains(keep, name) {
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
	for _, arg := range step.Exec {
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
func (r *Runner) startExternalRestore(ctx context.Context, status *restoreStatus, run externalRun, point externalpoints.Point, name string, labels map[string]string) error {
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
	scalars := sourceScalars(run.spec.Source)
	scalars["point.id"], scalars["point.location"], scalars["resource.id"], scalars["copy.name"] = point.ID, point.Location, run.resource, x.CopyName
	for k, v := range point.Outputs {
		scalars["point.outputs."+k] = v
	}
	timeout := int(l.Deadline / time.Second)
	_, _, err = r.externalJob(ctx, status, "restore", name, func() (*batch.Job, error) {
		return l.job(ctx, externalJob{
			Name: name, Labels: labels, Action: externalpoints.ActionRestore, Steps: run.proc.Actions.Restore, Runtime: run.proc.RuntimeRef,
			Credential: run.spec.Credentials.RestoreSecretRef.Name, Command: "external-step",
			Plan: func(i int, step externalStep) (any, error) {
				return actionPlan(externalpoints.ActionRestore, i, step, scalars,
					externalpoints.ActionPlan{Copy: run.proc.ExternalPoints.Copy, CopyName: x.CopyName, TimeoutSeconds: timeout}, "copy.id")
			},
			// every step is ended after its own time, within the Job's, so a step that hangs still leaves a report
			ReportCommand: "external-report", Report: externalpoints.ReportPlan{Copy: run.proc.ExternalPoints.Copy, CopyName: x.CopyName},
		})
	})
	if err != nil {
		if classOf(err, "") == failure.InvalidDeclaration {
			return failStep(status, "restore", failure.InvalidDeclaration, err, r.Now())
		}
		// the next pass lists again and starts the Job
		status.External.Point = nil
		return nil
	}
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
func (r *Runner) verifyJob(ctx context.Context, run externalRun, x *restoreExternal, name string, labels map[string]string) (*batch.Job, error) {
	l := r.External
	scalars := copyScalars(run.spec.Source, *x.Copy)
	var format Format
	if slices.ContainsFunc(run.proc.Actions.Verify, func(s externalStep) bool { return s.Bind != "" }) {
		var err error
		if _, format, _, err = r.verifyBinding(ctx, run, ""); err != nil {
			return nil, err
		}
	}
	no := false
	return l.job(ctx, externalJob{
		Name: name, Labels: labels, Action: externalpoints.ActionVerify, Steps: run.proc.Actions.Verify, Runtime: run.proc.RuntimeRef, Command: "external-step",
		Plan: func(i int, step externalStep) (any, error) {
			if step.Bind != "" && step.Bind != "store" {
				return nil, fmt.Errorf("verify step %d binds %s: a verify step of external points binds the store alone", i+1, step.Bind)
			}
			return actionPlan(externalpoints.ActionVerify, i, step, scalars, externalpoints.ActionPlan{CopyName: x.Copy.Name, CopyID: x.Copy.ID})
		},
		StepEnv: func(step externalStep) []core.EnvVar {
			if step.Bind == "" {
				return nil
			}
			var env []core.EnvVar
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

// releaseExternal removes a drill's copy: one Job per attempt, a new one at most every releaseRetry until one
// succeeds. Its steps are given the copy's ID from the Restore's own record, which only this Restore's restore Job
// wrote after the copy passed the guard, and nothing of the point or the store but the point's location.
func (r *Runner) releaseExternal(ctx context.Context, status *restoreStatus, run externalRun, uid string) (bool, error) {
	l, x := r.External, status.External
	if err := externalpoints.CheckCopy(*x.Copy, externalpoints.CopyName(uid), run.resource, x.Point.ID); err != nil {
		x.Unreleased = clip("the recorded copy is not this run's and is never released: " + err.Error())
		return true, nil
	}
	attempt := max(x.ReleaseAttempts, 1)
	name := shortName(uid, fmt.Sprintf("x-release-%d", attempt))
	scalars := copyScalars(run.spec.Source, *x.Copy)
	scalars["point.location"] = x.Point.Location
	build := func() (*batch.Job, error) {
		return l.job(ctx, externalJob{
			Name: name, Action: externalpoints.ActionRelease, Steps: run.proc.Actions.Release, Runtime: run.proc.RuntimeRef,
			Labels:     map[string]string{api.Key(labelExternalRestore): run.policy.GetName(), api.Key("run"): uid, api.Key("component"): "external-release"},
			Credential: run.spec.Credentials.RestoreSecretRef.Name, Command: "external-step",
			Plan: func(i int, step externalStep) (any, error) {
				return actionPlan(externalpoints.ActionRelease, i, step, scalars, externalpoints.ActionPlan{CopyName: x.Copy.Name, CopyID: x.Copy.ID})
			},
			ReportCommand: "external-report", Report: externalpoints.ReportPlan{},
		})
	}
	if stepState(*status, "release") == api.Failed {
		// the last attempt failed: the next one starts once releaseRetry passed since it started
		tried, _ := time.Parse(time.RFC3339, x.ReleaseTried)
		if r.Now().Sub(tried) < releaseRetry {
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
		x.Released, x.Unreleased = stamp(r.Now()), ""
		setStep(status, "release", api.Succeeded, fmt.Sprintf("removed the copy %s (%s)", x.Copy.Name, x.Copy.ID), r.Now())
		return true, nil
	}
	x.Unreleased = clip(fmt.Sprintf("release attempt %d of the copy %s (%s) failed: its steps' logs say why; the next attempt follows", attempt, x.Copy.Name, x.Copy.ID))
	_ = failStep(status, "release", failure.ToolFailed, errors.New(x.Unreleased), r.Now())
	return false, nil
}

// writeExternal stores the Restore's status when a move changed it.
func (r *Runner) writeExternal(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus) error {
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
		left += "."
	case x.Copy != nil:
		left = " The copy was removed."
	}
	exposed := ""
	if x.ExposedSeconds != nil {
		exposed = fmt.Sprintf(" It was reachable publicly for at most %d seconds.", *x.ExposedSeconds)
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
	// the record first: a Restore that says it ended has its record in the journal
	if err := r.keepExternalRecord(ctx, restore, spec, status); err != nil {
		return fmt.Errorf("the restore's record in the journal: %w", err)
	}
	if err := r.showExternalRestores(ctx, restore.GetNamespace(), spec.DataSetRef.Name); err != nil {
		return fmt.Errorf("the restore's record in the DataSet's status: %w", err)
	}
	return r.writeRestore(ctx, restore, status)
}

// maxExternalRecords is how many restores of a data set's external points the journal keeps, the newest.
const maxExternalRecords = 500

// externalRecordsKey is the key of a data set's records in its ConfigMap: JSON, gzip-compressed.
const externalRecordsKey = "restores.json.gz"

// ExternalRestoreRecord is the record of one finished restore of an external point, kept in the journal: it outlives
// the Restore, so who restored which point, how it ended, how long the copy was exposed and whether it was released
// stay known after the Restore is deleted or pruned.
type ExternalRestoreRecord struct {
	Restore   string `json:"restore"`
	UID       string `json:"uid"`
	Namespace string `json:"namespace"`
	DataSet   string `json:"dataSet"`
	Mode      string `json:"mode"`
	// RequestedBy is the person admission recorded; Schedule the tier rule of a scheduled restore test.
	RequestedBy string         `json:"requestedBy,omitempty"`
	Reason      string         `json:"reason,omitempty"`
	Schedule    map[string]any `json:"schedule,omitempty"`
	Started     string         `json:"started,omitempty"`
	Finished    string         `json:"finished"`
	// Phase is how the restore ended, Class and Message its outcome condition's reason and message.
	Phase    string          `json:"phase"`
	Class    string          `json:"class,omitempty"`
	Message  string          `json:"message,omitempty"`
	External restoreExternal `json:"external"`
}

// ExternalRecordsName names the ConfigMap in the journal that holds the records of a data set's restores of external
// points.
func ExternalRecordsName(namespace, dataSet string) string {
	return fmt.Sprintf("yoink-external-restores-%x", sha256.Sum256([]byte(namespace+"/"+dataSet)))[:48]
}

// ExternalRestoreRecords reads the records of a data set's restores of external points from the journal, oldest
// first; none when no restore of it ended yet.
func ExternalRestoreRecords(ctx context.Context, kube kubernetes.Interface, journal, namespace, dataSet string) ([]ExternalRestoreRecord, error) {
	cm, err := kube.CoreV1().ConfigMaps(journal).Get(ctx, ExternalRecordsName(namespace, dataSet), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return unpackRecords(cm.BinaryData[externalRecordsKey])
}

func unpackRecords(raw []byte) ([]ExternalRestoreRecord, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var records []ExternalRestoreRecord
	return records, json.NewDecoder(zr).Decode(&records)
}

// keepExternalRecord writes a finished Restore's record into its data set's ConfigMap in the journal: once per
// Restore, by its UID, keeping the newest maxExternalRecords.
func (r *Runner) keepExternalRecord(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	record := ExternalRestoreRecord{Restore: restore.GetName(), UID: string(restore.GetUID()), Namespace: restore.GetNamespace(), DataSet: spec.DataSetRef.Name,
		Mode: spec.Mode, RequestedBy: spec.Authorization.RequestedBy, Reason: spec.Reason, Finished: stamp(r.Now()), Phase: status.Phase}
	if created := restore.GetCreationTimestamp(); !created.IsZero() {
		record.Started = stamp(created.Time)
	}
	record.Schedule, _, _ = unstructured.NestedMap(restore.Object, "spec", "schedule")
	if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil {
		record.Class, record.Message = c.Reason, c.Message
	}
	if status.External != nil {
		record.External = *status.External
	}
	maps := r.Kube.CoreV1().ConfigMaps(r.Journal)
	name := ExternalRecordsName(record.Namespace, record.DataSet)
	cm, err := maps.Get(ctx, name, metav1.GetOptions{})
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return err
	}
	var records []ExternalRestoreRecord
	if !missing {
		// records that do not read back are not worth losing this one for
		records, _ = unpackRecords(cm.BinaryData[externalRecordsKey])
	}
	if slices.ContainsFunc(records, func(have ExternalRestoreRecord) bool { return have.UID == record.UID }) {
		return nil
	}
	records = append(records, record)
	if len(records) > maxExternalRecords {
		records = records[len(records)-maxExternalRecords:]
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return err
	}
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if missing {
		_, err = maps.Create(ctx, &core.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: r.Journal, Name: name, Labels: map[string]string{api.Key("component"): "external-restore-records"},
				Annotations: map[string]string{api.Key("data-set"): record.Namespace + "/" + record.DataSet}},
			BinaryData: map[string][]byte{externalRecordsKey: packed.Bytes()},
		}, metav1.CreateOptions{})
		return err
	}
	copy := cm.DeepCopy()
	copy.BinaryData = map[string][]byte{externalRecordsKey: packed.Bytes()}
	_, err = maps.Update(ctx, copy, metav1.UpdateOptions{})
	return err
}

// shownExternalRestores is how many finished restores a DataSet's status shows, the newest.
const shownExternalRestores = 10

// externalRestoreSummary is one finished restore in a DataSet's status.external.restores.
type externalRestoreSummary struct {
	Restore        string `json:"restore"`
	Mode           string `json:"mode,omitempty"`
	RequestedBy    string `json:"requestedBy,omitempty"`
	Finished       string `json:"finished"`
	Phase          string `json:"phase"`
	Point          string `json:"point,omitempty"`
	Copy           string `json:"copy,omitempty"`
	ExposedSeconds *int64 `json:"exposedSeconds,omitempty"`
	Released       string `json:"released,omitempty"`
	Unreleased     string `json:"unreleased,omitempty"`
}

// showExternalRestores writes the newest of the journal's records into the DataSet's status.external.restores, where
// whoever may read the DataSet sees them after their Restores are gone.
func (r *Runner) showExternalRestores(ctx context.Context, namespace, dataSet string) error {
	records, err := ExternalRestoreRecords(ctx, r.Kube, r.Journal, namespace, dataSet)
	if err != nil {
		return err
	}
	if len(records) > shownExternalRestores {
		records = records[len(records)-shownExternalRestores:]
	}
	shown := make([]externalRestoreSummary, len(records))
	for i, rec := range records {
		shown[i] = externalRestoreSummary{Restore: rec.Restore, Mode: rec.Mode, RequestedBy: rec.RequestedBy, Finished: rec.Finished, Phase: rec.Phase,
			ExposedSeconds: rec.External.ExposedSeconds, Released: rec.External.Released, Unreleased: rec.External.Unreleased}
		if len(shown[i].Unreleased) > maxListError {
			shown[i].Unreleased = shown[i].Unreleased[:maxListError]
		}
		if p := rec.External.Point; p != nil {
			shown[i].Point = p.ID
		}
		if c := rec.External.Copy; c != nil {
			shown[i].Copy = c.Name
		}
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"external": map[string]any{"restores": shown}}})
	if err != nil {
		return err
	}
	_, err = r.Platform.Resource(BoundSets).Namespace(namespace).Patch(ctx, dataSet, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-external"}, "status")
	if apierrors.IsNotFound(err) {
		return nil // the journal keeps the record of a data set that is gone
	}
	return err
}
