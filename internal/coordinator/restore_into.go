package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"
)

// FinalBackupStep is the step of an into that takes its final point.
const FinalBackupStep = "final-backup"

// intoActions are a frozen procedure's into steps and the bindings they write into the target through.
type intoActions struct {
	Artifacts map[string]struct {
		Path string `json:"path"`
	} `json:"artifacts"`
	IntoBindings map[string]struct {
		From      string `json:"from"`
		GrantRef  string `json:"grantRef"`
		ConfigRef string `json:"configRef"`
	} `json:"intoBindings"`
	Actions struct {
		Into []stepAction `json:"into"`
	} `json:"actions"`
}

// finalBackupName is the Backup an into takes of its data set before it restores.
func finalBackupName(uid string) string { return shortName(uid, "final") }

// reconcileInto moves a data set's newest data into another existing store of its namespace, as one request: it takes a
// final point of the data set with a Backup of its own, fetches that point and runs the procedure's into steps, which
// write into the target the reviewer stamped (spec.authorization.target and targetUID) through the procedure's into
// bindings. The data set's own store and its app are never touched; switching the app to the target is a person's change.
func (r *Runner) reconcileInto(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	auth := spec.Authorization
	if spec.RecoveryPointRef.ID != "" || auth.Target.Kind == "" || auth.Target.Name == "" || auth.TargetUID == "" {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, errors.New("an into names its target, as admission stamped it, and no point")))
	}
	if status.Phase == "" {
		status.Phase = api.Running
		status.outcome(metav1.ConditionUnknown, "Running", "taking the final point", restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	point, done, err := r.finalPoint(ctx, restore, spec, &status)
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	declared, err := r.Catalogs.PointCatalog(ctx, restore.GetNamespace(), spec.DataSetRef.Name, point)
	if err != nil {
		return r.restoreError(ctx, restore, status, fmt.Errorf("read the point's catalog: %w", err))
	}
	c, err := pointCatalog(declared.Catalog, spec.identity(restore.GetNamespace()))
	if err != nil {
		return r.finishRestore(ctx, restore, status, err)
	}
	if c, declared.Catalog, status.Procedure, err = r.replacedProcedure(ctx, c, declared.Catalog, declared.Run); err != nil {
		return r.restoreError(ctx, restore, status, err)
	}
	// the final point's frozen procedure decides, which the reviewer checked against the live one
	targets, err := enrollment.IntoTargets(c.Procedure)
	kind := enrollment.StoreType{APIVersion: auth.Target.APIVersion, Kind: auth.Target.Kind}
	if err == nil && !slices.Contains(targets, kind) {
		err = enrollment.IntoRefusedError{Procedure: enrollment.Procedure{Kind: c.Procedure.GetKind(), Name: c.Procedure.GetName()}, Target: kind}
	}
	if err != nil {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, err))
	}
	status.Backup, status.PointDataSetUID = declared.Run, string(c.DataSet.GetUID())
	if err := r.ensureRunVolume(ctx, restore); err != nil {
		return err
	}
	if err := r.ensureClaimAccount(ctx, restore.GetNamespace(), StepServiceAccount); err != nil {
		return err
	}
	done, err = r.fetchPoint(ctx, restore, spec.DataSetRef.Name, point, len(declared.Evidence), &status)
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	var proc intoActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return err
	}
	for i, action := range proc.Actions.Into {
		done, err := r.intoStep(ctx, restore, c, declared, proc, spec, point, i+1, action, &status)
		if err != nil || !done {
			return r.restoreError(ctx, restore, status, err)
		}
	}
	return r.finishRestore(ctx, restore, status, nil)
}

// pointCatalog reads a point's frozen catalog, which must be of the Restore's data set identity.
func pointCatalog(catalog []byte, want enrollment.Identity) (enrollment.CaptureCatalog, error) {
	var c enrollment.CaptureCatalog
	if err := json.Unmarshal(catalog, &c); err != nil {
		return c, fmt.Errorf("the point's catalog: %w", err)
	}
	if c.DataSet == nil || c.Profile == nil || c.Procedure == nil {
		return c, failure.Classed(failure.InvalidDeclaration, errors.New("the point's catalog lacks its DataSet, procedure or target profile"))
	}
	identity, err := c.Identity()
	if err != nil {
		return c, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point's catalog: %w", err))
	}
	if identity != want {
		return c, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point is of %s, the Restore's DataSet protects %s", identity, want))
	}
	return c, nil
}

// finalPoint takes the into's final point: a Backup of the data set, requested in the Restore's name with its reason and
// owned by the DataSet like any other, whose sealed point the Restore records (status.finalBackup, finalPoint). A
// Backup that fails or is stopped fails the into before it writes anything.
func (r *Runner) finalPoint(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status *restoreStatus) (string, bool, error) {
	if status.FinalPoint != "" {
		return status.FinalPoint, true, nil
	}
	ns, name := restore.GetNamespace(), finalBackupName(string(restore.GetUID()))
	backups := r.Platform.Resource(Backups).Namespace(ns)
	backup, err := backups.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && status.FinalBackup == "" {
		ds, dsErr := r.Platform.Resource(api.DataSets).Namespace(ns).Get(ctx, spec.DataSetRef.Name, metav1.GetOptions{})
		if dsErr != nil {
			return "", false, dsErr
		}
		reason := fmt.Sprintf("the final point of Restore %s into %s %s: %s", restore.GetName(), spec.Authorization.Target.Kind, spec.Authorization.Target.Name, spec.Reason)
		want := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": Backups.GroupVersion().String(), "kind": "Backup",
			"metadata": map[string]any{"namespace": ns, "name": name, "ownerReferences": dataSetOwner(ds),
				"labels": map[string]any{api.Key("restore"): string(restore.GetUID())}},
			"spec": map[string]any{"dataSetRef": map[string]any{"name": spec.DataSetRef.Name}, "trigger": "request", "reason": truncate(reason, maxRunReason)},
		}}
		if backup, err = backups.Create(ctx, want, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
			backup, err = backups.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if apierrors.IsNotFound(err) {
		return "", false, failStep(status, FinalBackupStep, failure.PlatformError, fmt.Errorf("the final Backup %s is gone", name), r.Now())
	}
	if err != nil {
		return "", false, err
	}
	if status.FinalBackup == "" {
		status.FinalBackup = name
		setStep(status, FinalBackupStep, api.Running, "backing up "+spec.DataSetRef.Name, r.Now())
		if err := r.writeRestore(ctx, restore, *status); err != nil {
			return "", false, err
		}
	}
	var run RunStatus
	if err := api.Decode(backup.Object, &run, "status"); err != nil {
		return "", false, err
	}
	switch run.Phase {
	case api.RunSucceeded:
		if run.Point == nil || !api.ValidRecoveryPointID(run.Point.ID) {
			return "", false, failStep(status, FinalBackupStep, failure.PlatformError, fmt.Errorf("the final Backup %s sealed no point", name), r.Now())
		}
		status.FinalPoint = run.Point.ID
		setStep(status, FinalBackupStep, api.Succeeded, "sealed "+run.Point.ID, r.Now())
		return run.Point.ID, true, r.writeRestore(ctx, restore, *status)
	case api.RunFailed, api.RunStopped:
		class := failure.Class(run.Reason)
		if !failure.Known(run.Reason) {
			class = failure.PlatformError
		}
		return "", false, failStep(status, FinalBackupStep, class, fmt.Errorf("the final Backup %s %s: %s", name, run.Phase, run.Message), r.Now())
	}
	return "", false, nil
}

// maxRunReason is the longest reason a run's spec takes.
const maxRunReason = 1024

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// intoStep releases and observes one into step: in the run volume with the fetched point, as yoink-step, writing into
// the target through its into binding, a grant on the target as admission found it (targetUID).
func (r *Runner) intoStep(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, declared PointDeclarations, proc intoActions,
	spec restoreSpec, point string, index int, action stepAction, status *restoreStatus) (bool, error) {
	label := fmt.Sprintf("into-%d", index)
	switch stepState(*status, label) {
	case api.Succeeded:
		return true, nil
	case api.Failed:
		return false, failure.Classed(failure.Class(stepReasonOf(*status, label)), fmt.Errorf("%s failed", label))
	}
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	name := shortName(uid, fmt.Sprintf("i%d", index))
	request := map[string]any{"phase": "into", "stepIndex": index, "runID": uid, "timeout": r.StepDeadline.String(), "recoveryPointID": point}
	if action.Stdin != nil {
		artifact := proc.Artifacts[action.Stdin.Artifact]
		i := slices.IndexFunc(declared.Evidence, func(e procedure.Input) bool { return e.Path == artifact.Path })
		if i < 0 {
			return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point holds no evidence of %s", artifact.Path))
		}
		request["fileEvidence"] = map[string]any{action.Stdin.Artifact: map[string]any{"bytes": declared.Evidence[i].Bytes, "digest": declared.Evidence[i].Digest}}
	}
	release := stepRelease{Owner: restore, Name: name, Label: label, Attempt: label, RunVolume: runVolumeName(restore), Request: request}
	if action.Bind != "" {
		b, ok := proc.IntoBindings[action.Bind]
		if !ok || b.From != "target" || b.GrantRef == "" || b.ConfigRef == "" {
			return false, declaration(fmt.Errorf("into binding %q names no grant and format of the target", action.Bind))
		}
		t := spec.Authorization.Target
		target, err := r.Registrations.BindingSource(ctx, ns, t.APIVersion, t.Kind, t.Name, types.UID(spec.Authorization.TargetUID))
		if err != nil {
			return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the target %s %s: %w", t.Kind, t.Name, err))
		}
		granted, err := r.grantBinding(ctx, ns, name, action.Bind, bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}, target, target.GetUID())
		if err != nil {
			return false, err
		}
		release.Granted = granted
		release.SubjectUID = string(target.GetUID())
		if len(granted.Binding.Env) > 0 {
			request["inheritEnv"] = slices.Sorted(maps.Keys(granted.Binding.Env))
		}
	}
	released, err := r.release(ctx, c, declared.Catalog, release)
	if err != nil {
		return false, err
	}
	if stepState(*status, label) == "" {
		setStep(status, label, api.Running, "", r.Now())
	}
	setStepReplacements(status, label, released.Runtime)
	step := StepStatus{Job: name, Digest: released.Digest, Attempts: stepAttempts(*status, label)}
	done, err := r.observe(ctx, restore, label, &step)
	setAttempts(status, label, step.Attempts)
	if err != nil || !done {
		return false, err
	}
	// what the step was granted ends with the step
	if err := r.releaseGranted(ctx, ns, name); err != nil {
		return false, err
	}
	if step.State == StepFailed {
		return false, failStep(status, label, failure.Class(step.Reason), errors.New(step.Message), r.Now())
	}
	for k, v := range step.Outputs {
		if status.Checked == nil {
			status.Checked = map[string]string{}
		}
		status.Checked[k] = v
	}
	setStep(status, label, api.Succeeded, "", r.Now())
	return true, nil
}
