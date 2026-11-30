package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	batch "k8s.io/api/batch/v1"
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
		Type      string `json:"type"`
		Path      string `json:"path"`
		Inventory string `json:"inventory"`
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
	var chained procedureSpec
	if err := api.Decode(c.Procedure.Object, &chained, "spec"); err == nil && chained.Chain != nil {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, errors.New(
			"an into moves one point, and this data set's points are deltas (its procedure declares a chain): write every point from a date on with yoink --offline restore --since <time>")))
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
	done, err = r.runInto(ctx, restore, c, declared, spec, point, &status)
	if err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	return r.finishRestore(ctx, restore, status, nil)
}

// runInto runs a fetched point's into steps group by group, which write into a real store: an into's target or a
// beside's new store (writeTarget). It reports whether every group finished.
func (r *Runner) runInto(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, declared PointDeclarations, spec restoreSpec,
	point string, status *restoreStatus) (bool, error) {
	var proc intoActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return false, err
	}
	groups, err := phaseGroups(c, "into", StepServiceAccount)
	if err != nil {
		return false, err
	}
	for _, g := range groups {
		if action := proc.Actions.Into[g.Start]; action.Materialize != nil {
			done, err := r.materializeInto(ctx, restore, proc, spec, point, declared, g.Start+1, *action.Materialize, status)
			if err != nil || !done {
				return false, err
			}
			continue
		}
		done, err := r.intoGroup(ctx, restore, c, declared, proc, spec, point, g, status)
		if err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

// writeTarget is the store a Restore's into steps write into: a beside's new store of the recorded UID, or an into's
// target as admission found it (targetUID).
func (r *Runner) writeTarget(ctx context.Context, ns string, spec restoreSpec, status restoreStatus) (*unstructured.Unstructured, error) {
	if spec.Mode == api.ModeBeside {
		return r.besideTarget(ctx, ns, status)
	}
	t := spec.Authorization.Target
	target, err := r.Registrations.BindingSource(ctx, ns, t.APIVersion, t.Kind, t.Name, types.UID(spec.Authorization.TargetUID))
	if err != nil {
		return nil, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the target %s %s: %w", t.Kind, t.Name, err))
	}
	return target, nil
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

// intoGroup releases and observes one group of into steps in one Job: in the run volume with the fetched point, as
// yoink-step, writing into the store through their into binding, a grant on the store (writeTarget).
func (r *Runner) intoGroup(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, declared PointDeclarations, proc intoActions,
	spec restoreSpec, point string, g stepGroupRange, status *restoreStatus) (bool, error) {
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	name := shortName(uid, fmt.Sprintf("i%d", g.Start+1))
	release := stepRelease{Owner: restore, Name: name, RunVolume: runVolumeName(restore)}
	var inherit []string
	binds := make([]string, 0, g.End-g.Start)
	for _, a := range proc.Actions.Into[g.Start:g.End] {
		binds = append(binds, a.Bind)
	}
	if bind := cmp.Or(binds...); bind != "" && !groupSettled(*status, "into", g) {
		b, ok := proc.IntoBindings[bind]
		if !ok || b.From != "target" || b.GrantRef == "" || b.ConfigRef == "" {
			return false, declaration(fmt.Errorf("into binding %q names no grant and format of the target", bind))
		}
		target, err := r.writeTarget(ctx, ns, spec, *status)
		if err != nil {
			return false, err
		}
		granted, err := r.grantBinding(ctx, ns, name, bind, bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}, target, target.GetUID())
		if err != nil {
			return false, err
		}
		release.Granted = granted
		release.SubjectUID = string(target.GetUID())
		inherit = slices.Sorted(maps.Keys(granted.Binding.Env))
	}
	for i := g.Start; i < g.End; i++ {
		action, index := proc.Actions.Into[i], i+1
		request := map[string]any{"phase": "into", "stepIndex": index, "runID": uid, "timeout": r.StepDeadline.String(), "recoveryPointID": point}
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
		label := fmt.Sprintf("into-%d", index)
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

// groupSettled reports whether every step of a group has a final state on the Restore: nothing of it runs again.
func groupSettled(status restoreStatus, phase string, g stepGroupRange) bool {
	for i := g.Start; i < g.End; i++ {
		if s := stepState(status, fmt.Sprintf("%s-%d", phase, i+1)); s != api.Succeeded && s != api.Failed {
			return false
		}
	}
	return true
}

// materializeInto runs and observes an into's materialize step: a platform Job as yoink-fetch writes a versioned object
// set of the final point whole into the bucket of an into binding of the target, which must exist and be empty, with
// a job-owned copy of what the binding's grant gives for the target (or into a directory of the run volume).
func (r *Runner) materializeInto(ctx context.Context, restore *unstructured.Unstructured, proc intoActions, spec restoreSpec, point string,
	declared PointDeclarations, index int, m materializeAction, status *restoreStatus) (bool, error) {
	label := fmt.Sprintf("into-%d", index)
	switch stepState(*status, label) {
	case api.Succeeded:
		return true, nil
	case api.Failed:
		return false, failure.Classed(failure.Class(stepReasonOf(*status, label)), fmt.Errorf("%s failed", label))
	}
	artifact, ok := proc.Artifacts[m.Artifact]
	if !ok || artifact.Type != "versionedObjectSet" || !m.PreserveObjectKeys || m.Sample != nil {
		return false, failStep(status, label, failure.InvalidDeclaration, fmt.Errorf("an into's materialize writes the whole versioned object set %s under its keys", m.Artifact), r.Now())
	}
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	want := MaterializeJob{
		Namespace: ns, Name: shortName(uid, fmt.Sprintf("i%d", index)), Owner: owner(restore), PlatformImage: r.PlatformImage, Broker: r.Broker,
		DataSet: spec.DataSetRef.Name, Point: point, Artifact: m.Artifact, Inventory: artifact.Inventory, Written: m.WrittenInventory, Workers: ObjectWorkersFor(m.Workers, MaterializeObjectWorkers, declared.Objects, declared.ObjectBytes), KeysFrom: m.KeysFrom,
		RunVolumeClaim: runVolumeName(restore), Deadline: r.StepDeadline,
		Labels: map[string]string{api.Key("run"): uid, api.Key("step"): label, "app.kubernetes.io/name": FetchAccount},
	}
	var copyGrant func(job *batch.Job) error
	if w := workDestination.FindStringSubmatch(m.Destination); w != nil {
		want.Dir = "/work/" + w[1]
	} else {
		bind, found := strings.CutPrefix(m.Destination, "into.")
		b, ok := proc.IntoBindings[bind]
		if !found || !ok || b.From != "target" || b.GrantRef == "" || b.ConfigRef == "" {
			return false, failStep(status, label, failure.InvalidDeclaration, fmt.Errorf("destination %q names no into binding of the target", m.Destination), r.Now())
		}
		var err error
		if copyGrant, err = r.intoBucketGrant(ctx, ns, spec, *status, b.GrantRef, b.ConfigRef); err != nil {
			return false, failStep(status, label, failure.ClassOf(err), err, r.Now())
		}
		want.TargetSecret, want.ExistingEmpty = want.Name+"-target", true
	}
	built, err := want.Build()
	if err != nil {
		return false, err
	}
	job, err := r.createOrGetJob(ctx, built, restore.GetUID())
	if err != nil {
		return false, err
	}
	if copyGrant != nil {
		if err := copyGrant(job); err != nil {
			return false, err
		}
	}
	return r.observeMaterialize(ctx, job, label, m, status)
}

// intoBucketGrant resolves an into binding's grant for the store the into steps write into (writeTarget) to a Secret's keys that
// name a bucket and its key, and returns how to copy them for the materialize Job, owned by it.
func (r *Runner) intoBucketGrant(ctx context.Context, ns string, spec restoreSpec, status restoreStatus, grantRef, configRef string) (func(*batch.Job) error, error) {
	target, err := r.writeTarget(ctx, ns, spec, status)
	if err != nil {
		return nil, err
	}
	g, f, err := r.bindingResources(ctx, grantRef, configRef)
	if err != nil {
		return nil, declaration(err)
	}
	granted, err := g.Resolve(ns, target)
	if err == nil {
		err = f.Check(granted)
	}
	if err != nil {
		return nil, declaration(err)
	}
	if granted.Secret == "" || len(granted.Files) > 0 || granted.Token != nil || granted.Claim != "" {
		return nil, declaration(fmt.Errorf("the into's grant %s gives a materialize a Secret's keys and nothing else", grantRef))
	}
	for _, k := range targetBucketKeys {
		if !slices.Contains(granted.Keys, k) {
			return nil, declaration(fmt.Errorf("the into's grant %s lacks %s: a bucket destination needs %s", grantRef, k, strings.Join(targetBucketKeys, ", ")))
		}
	}
	return func(job *batch.Job) error {
		secrets := r.Kube.CoreV1().Secrets(ns)
		id := GrantIdentity{Name: job.Name + "-target", JobName: job.Name, JobUID: job.UID, SourceUID: target.GetUID(), GrantRef: grantRef, ConfigRef: configRef}
		if _, err := secrets.Get(ctx, id.Name, metav1.GetOptions{}); err == nil || !apierrors.IsNotFound(err) {
			return err
		}
		data, _, err := grantedData(granted, func(name string) (map[string][]byte, error) {
			source, err := secrets.Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}
			return source.Data, nil
		}, nil)
		if err != nil {
			return declaration(err)
		}
		_, _, err = getOrCreate(ctx, secrets, GrantSecret(ns, data, id))
		return err
	}, nil
}
