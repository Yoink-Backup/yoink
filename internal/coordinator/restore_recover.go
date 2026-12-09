package coordinator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
)

// DrillStep is the step of a recover that restored and verified its point in a private target before the recover
// steps write into the subject.
const DrillStep = "drill"

// recoverActions are a frozen procedure's recover steps and the bindings they write into the subject through.
type recoverActions struct {
	Artifacts map[string]struct {
		Path string `json:"path"`
	} `json:"artifacts"`
	RecoverBindings map[string]struct {
		From      string `json:"from"`
		GrantRef  string `json:"grantRef"`
		ConfigRef string `json:"configRef"`
	} `json:"recoverBindings"`
	Actions struct {
		Recover []stepAction `json:"recover"`
	} `json:"actions"`
}

// reconcileRecover overwrites a data set's own subject with a chosen point, as one request: it takes a final point of
// the subject first (unless the person skipped it), so the overwrite can be undone; restores the chosen point into a
// private target and verifies it there, as a restore test does, so a point that does not restore never reaches the live
// store; removes that target; checks that the workloads the procedure names as stopped run no Pod; and only then runs
// the procedure's recover steps, which write into the subject through its recoverBindings and check it there. Stopping
// and starting the app stay the person's change.
func (r *Runner) reconcileRecover(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	auth := spec.Authorization
	if spec.RecoveryPointRef.ID == "" || auth.Target.Kind != "" || auth.TargetUID != "" || spec.Import.Name != "" || auth.SubjectUID == "" {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, errors.New("a recover names its point and the subject admission stamped, and no target or import")))
	}
	ns, point := restore.GetNamespace(), spec.RecoveryPointRef.ID
	if status.Phase == "" {
		status.Phase = api.Running
		status.outcome(metav1.ConditionUnknown, "Running", "reading the point", restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	declared, err := r.Catalogs.PointCatalog(ctx, ns, spec.DataSetRef.Name, point)
	if err != nil {
		return r.restoreError(ctx, restore, status, fmt.Errorf("read the point's catalog: %w", err))
	}
	c, err := pointCatalog(declared.Catalog, spec.identity(ns))
	if err != nil {
		return r.finishRestore(ctx, restore, status, err)
	}
	if c, declared.Catalog, status.Procedure, err = r.replacedProcedure(ctx, c, declared.Catalog, declared.Run); err != nil {
		return r.restoreError(ctx, restore, status, err)
	}
	r.recordStepImage(restore, c, &status)
	var chained procedureSpec
	if err := api.Decode(c.Procedure.Object, &chained, "spec"); err == nil && chained.Chain != nil {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, errors.New(
			"a recover writes one point, and this data set's points are deltas (its procedure declares a chain): write every point from a date on with yoink --offline restore --since <time>")))
	}
	// the point's frozen procedure decides, which admission checked against the live one
	recovers, err := enrollment.Recover(c.Procedure)
	if err == nil && recovers == nil {
		err = enrollment.RecoverRefusedError{Procedure: enrollment.Procedure{Kind: c.Procedure.GetKind(), Name: c.Procedure.GetName()}}
	}
	if err != nil {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, err))
	}
	status.Backup, status.PointDataSetUID = declared.Run, string(c.DataSet.GetUID())
	if status.Overwrites == "" {
		// what the recover overwrites and loses, recorded before anything else runs
		status.Overwrites = recovers.Overwrites(declared.Run)
		status.outcome(metav1.ConditionUnknown, "Running", status.Overwrites, restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	// the stopped workloads stay stopped while the recover runs (files/policies/recover-hold.yaml); a change test
	// recovers a disposable fixture that opted in (api.LabelChangeTestRecover), whose app may run
	stopped := recovers.Stopped
	if spec.ChangeTest != nil {
		stopped = nil
	}
	if err := r.ensureRecoverHold(ctx, restore, stopped); err != nil {
		return err
	}
	if spec.FinalPoint != api.FinalPointSkip {
		if _, done, err := r.finalPoint(ctx, restore, spec, &status); err != nil || !done {
			return r.restoreError(ctx, restore, status, err)
		}
	}
	if err := r.ensureRunVolume(ctx, restore); err != nil {
		return err
	}
	if err := r.ensureClaimAccount(ctx, ns, StepServiceAccount); err != nil {
		return err
	}
	if stepState(status, DrillStep) != api.Succeeded {
		setStep(&status, DrillStep, api.Running, "restoring the point into a private target", r.Now())
		done, err := r.drillPoint(ctx, restore, spec, c, declared, &status)
		if err != nil || !done {
			return r.restoreError(ctx, restore, status, err)
		}
		setStep(&status, DrillStep, api.Succeeded, "the point restored and verified in a private target", r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	// the private target goes before anything writes into the subject
	if err := r.removeTarget(ctx, restore); err != nil {
		return err
	}
	done, err := r.runRecover(ctx, restore, c, declared, spec, stopped, &status)
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	return r.finishRestore(ctx, restore, status, nil)
}

// LabelRecoverHold, "true" on a ConfigMap of the journal namespace, makes it a parameter object of the chart's policy
// yoink-recover-hold: the recover hold of one running Restore in mode recover.
var LabelRecoverHold = api.Key("recover-hold")

// recoverHoldName is the parameter object of a recover's hold in the journal namespace.
func recoverHoldName(uid string) string { return shortName(uid, "hold") }

// ensureRecoverHold writes the parameter object of the chart's policy yoink-recover-hold for a running recover: while
// it exists, nobody scales up or rolls out the workloads the recover's procedure names as stopped. A recover without
// stopped workloads holds nothing; finishRestore removes the object once the recover ends.
func (r *Runner) ensureRecoverHold(ctx context.Context, restore *unstructured.Unstructured, stopped []enrollment.Workload) error {
	if len(stopped) == 0 {
		return nil
	}
	workloads := make([]string, len(stopped))
	for i, w := range stopped {
		workloads[i] = w.Kind + "/" + w.Name
	}
	uid := string(restore.GetUID())
	hold := &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Journal, Name: recoverHoldName(uid), Labels: map[string]string{LabelRecoverHold: "true", api.Key("run"): uid}},
		Data:       map[string]string{"namespace": restore.GetNamespace(), "workloads": strings.Join(workloads, ","), "restore": restore.GetNamespace() + "/" + restore.GetName()},
	}
	_, err := r.Kube.CoreV1().ConfigMaps(r.Journal).Create(ctx, hold, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// stoppedWorkloads fails a recover while a workload its procedure names as stopped runs a Pod or asks for one: what the
// app writes while the recover writes would be lost or mixed in. Stopping it is the person's change, never the
// platform's; an absent workload runs nothing.
func (r *Runner) stoppedWorkloads(ctx context.Context, ns string, workloads []enrollment.Workload) error {
	var running []string
	for _, w := range workloads {
		var want, have int32
		switch w.Kind {
		case "Deployment":
			d, err := r.Kube.AppsV1().Deployments(ns).Get(ctx, w.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			want, have = ptrValue(d.Spec.Replicas, 1), d.Status.Replicas
		case "StatefulSet":
			s, err := r.Kube.AppsV1().StatefulSets(ns).Get(ctx, w.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			want, have = ptrValue(s.Spec.Replicas, 1), s.Status.Replicas
		default:
			return failure.Classed(failure.InvalidDeclaration, fmt.Errorf("a recover's stopped workload %s is no Deployment or StatefulSet", w))
		}
		if want > 0 || have > 0 {
			running = append(running, fmt.Sprintf("%s (%d of %d replicas)", w, have, want))
		}
	}
	if len(running) > 0 {
		return failure.Classed(failure.SubjectNotReady, fmt.Errorf("the recover writes into the subject only while these run no Pod, which stopping is your change: %s", strings.Join(running, ", ")))
	}
	return nil
}

func ptrValue(p *int32, fallback int32) int32 {
	if p == nil {
		return fallback
	}
	return *p
}

// runRecover runs a fetched point's recover steps group by group, which write into the data set's own subject, each
// group only while the stopped workloads run no Pod: one scaled up while the recover writes fails it before its next
// group. It reports whether every group finished.
func (r *Runner) runRecover(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, declared PointDeclarations, spec restoreSpec,
	stopped []enrollment.Workload, status *restoreStatus) (bool, error) {
	var proc recoverActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return false, err
	}
	groups, err := phaseGroups(c, "recover", StepServiceAccount)
	if err != nil {
		return false, err
	}
	for _, g := range groups {
		if !groupSettled(*status, "recover", g) && stepState(*status, fmt.Sprintf("recover-%d", g.Start+1)) == "" {
			if err := r.stoppedWorkloads(ctx, restore.GetNamespace(), stopped); err != nil {
				return false, err
			}
		}
		done, err := r.recoverGroup(ctx, restore, c, declared, proc, spec, g, status)
		if err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

// recoverGroup releases and observes one group of recover steps in one Job: in the run volume with the fetched point,
// as yoink-step, writing into the subject through their recover binding, a grant on the subject as it is now.
func (r *Runner) recoverGroup(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, declared PointDeclarations, proc recoverActions,
	spec restoreSpec, g stepGroupRange, status *restoreStatus) (bool, error) {
	ns, uid, point := restore.GetNamespace(), string(restore.GetUID()), spec.RecoveryPointRef.ID
	name := shortName(uid, fmt.Sprintf("%s%d", jobLetter["recover"], g.Start+1))
	release := stepRelease{Owner: restore, Name: name, RunVolume: runVolumeName(restore)}
	var inherit []string
	binds := make([]string, 0, g.End-g.Start)
	for _, a := range proc.Actions.Recover[g.Start:g.End] {
		binds = append(binds, a.Bind)
	}
	if bind := cmp.Or(binds...); bind != "" && !groupSettled(*status, "recover", g) {
		b, ok := proc.RecoverBindings[bind]
		if !ok || b.From != "subjectRef" || b.GrantRef == "" || b.ConfigRef == "" {
			return false, declaration(fmt.Errorf("recover binding %q names no grant and format of the subject", bind))
		}
		subject, err := r.currentStore(ctx, restore, spec)
		if err != nil {
			return false, err
		}
		if string(subject.GetUID()) != spec.Authorization.SubjectUID {
			return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the subject %s %s was replaced since the recover was admitted", subject.GetKind(), subject.GetName()))
		}
		granted, err := r.grantBinding(ctx, ns, name, bind, bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}, subject, subject.GetUID())
		if err != nil {
			return false, err
		}
		release.Granted = granted
		release.SubjectUID = string(subject.GetUID())
		inherit = slices.Sorted(maps.Keys(granted.Binding.Env))
	}
	for i := g.Start; i < g.End; i++ {
		action, index := proc.Actions.Recover[i], i+1
		request := map[string]any{"phase": "recover", "stepIndex": index, "runID": uid, "timeout": r.StepDeadline.String(), "recoveryPointID": point}
		if scalars := PointOutputScalars(declared.Outputs); len(scalars) > 0 {
			request["scalars"] = scalars
		}
		if action.Stdin != nil {
			artifact := proc.Artifacts[action.Stdin.Artifact]
			i := slices.IndexFunc(declared.Evidence, func(e procedure.Input) bool { return e.Path == artifact.Path })
			if i < 0 {
				return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point holds no evidence of %s", artifact.Path))
			}
			request["fileEvidence"] = map[string]any{action.Stdin.Artifact: map[string]any{"bytes": declared.Evidence[i].Bytes, "digest": declared.Evidence[i].Digest}}
		}
		if action.Bind != "" && len(inherit) > 0 {
			request["inheritEnv"] = inherit
		}
		label := fmt.Sprintf("recover-%d", index)
		release.Steps = append(release.Steps, releaseStep{Label: label, Attempt: label, Request: request})
	}
	return r.runRestoreGroup(ctx, restore, c, declared.Catalog, release, status, func(_ int, step StepStatus) (string, error) {
		for k, v := range step.Outputs {
			if status.Checked == nil {
				status.Checked = map[string]string{}
			}
			status.Checked[k] = v
		}
		return "", nil
	})
}
