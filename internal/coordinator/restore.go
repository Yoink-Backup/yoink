package coordinator

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Resources of procedure Restores.
var (
	Restores         = api.DataSets.GroupVersion().WithResource("restores")
	RecoveryServices = api.DataSets.GroupVersion().WithResource("clusterrecoveryservices")
	Runtimes         = api.DataSets.GroupVersion().WithResource("clusterbackupruntimes")
	// NamespacedRecoveryServices and NamespacedRuntimes are an application namespace's own.
	NamespacedRecoveryServices = api.DataSets.GroupVersion().WithResource("recoveryservices")
	NamespacedRuntimes         = api.DataSets.GroupVersion().WithResource("backupruntimes")
)

// Accounts of a Restore's Jobs and target Pods in the DataSet's namespace.
const (
	FetchAccount  = "yoink-fetch"
	TargetAccount = "yoink-target"
)

// Catalogs reads what a point declares in clear from the repository, through the broker.
type Catalogs interface {
	PointCatalog(ctx context.Context, namespace, dataSet, point string) (PointDeclarations, error)
	// ImportCatalog reads the point of another cluster's data set (namespace and dataSet as that cluster names them)
	// through the ClusterBackupImport name, which lists it.
	ImportCatalog(ctx context.Context, name, namespace, dataSet, point string) (PointDeclarations, error)
	// CopyCatalog reads the point's copy at a site, and no other.
	CopyCatalog(ctx context.Context, site, namespace, dataSet, point string) (PointDeclarations, error)
}

// Chains reads a chained data set's links around a point from the repository's manifests, through the broker.
type Chains interface {
	Chain(ctx context.Context, namespace, dataSet, point, site string) (broker.ChainAnswer, error)
}

// PointDeclarations are what a point holds in clear beside its manifest, which vouches for both: the repository run, the
// frozen catalog its restore steps run from and the length and SHA-256 of each of its files.
type PointDeclarations struct {
	Run      string
	Catalog  []byte
	Evidence []procedure.Input
	// Outputs are the capture outputs the point's manifest records (repository.OutputsOf), which its restore, verify
	// and into steps read as $(point.outputs.<name>).
	Outputs map[string]string
}

type restoreSpec struct {
	Mode       string `json:"mode"`
	DataSetRef struct {
		Name string `json:"name"`
	} `json:"dataSetRef"`
	RecoveryPointRef struct {
		ID string `json:"id"`
	} `json:"recoveryPointRef"`
	Authorization api.RestoreAuthorization `json:"authorization"`
	Reason        string                   `json:"reason"`
	Stop          *api.RunStop             `json:"stop"`
	// Import is an into's from another cluster's backups: the import, its data set and the point.
	Import api.RestoreImport `json:"import"`
	// Schedule is a scheduled restore test's, zero for any other Restore. Its Site is where every read of the point goes.
	Schedule api.RunSchedule `json:"schedule"`
	// FinalPoint is a recover's: Skip takes no final point of the subject before it is overwritten.
	FinalPoint string `json:"finalPoint"`
	// ChangeTest is a change test's (ChangeTester): the digest it proves and the platform image its steps run with.
	ChangeTest *struct {
		Digest    string `json:"digest"`
		StepImage string `json:"stepImage"`
	} `json:"changeTest"`
}

// identity is the data set identity the restore reviewer stamped: the Restore's namespace and the cluster and store
// it found.
func (s restoreSpec) identity(namespace string) enrollment.Identity {
	a := s.Authorization
	return enrollment.Identity{Cluster: a.Cluster, Namespace: namespace, APIVersion: a.Store.APIVersion, Kind: a.Store.Kind, Name: a.Store.Name}
}

type restoreStatus struct {
	Phase  string `json:"phase,omitempty"`
	Run    string `json:"run,omitempty"`
	Backup string `json:"backup,omitempty"`
	// PointDataSetUID is the registration the point came from: the UID of the DataSet that took it, which is an
	// earlier one than the Restore's when the store and its DataSet were deleted and recreated.
	PointDataSetUID string `json:"pointDataSetUID,omitempty"`
	// OlderPoint is set on a person's restore test of a point that was not the data set's newest one at the request.
	OlderPoint bool `json:"olderPoint,omitempty"`
	// FinalBackup and FinalPoint are an into's: the Backup it took of its data set and the point it sealed.
	FinalBackup string `json:"finalBackup,omitempty"`
	FinalPoint  string `json:"finalPoint,omitempty"`
	// Nothing is why a restore of a procedure that counts what it wrote (spec.restoredCount) wrote nothing, which its
	// outcome says (api.RestoredNothing); set in the pass that ran its steps, never stored.
	Nothing string `json:"-"`
	// Overwrites is a recover's: what it overwrites and loses, as its procedure says it, with the point's time.
	Overwrites string `json:"overwrites,omitempty"`
	// Checked is what an into's or a recover's steps reported as they checked the target: their string outputs by
	// name, such as how many tables, rows and sequences matched the point.
	Checked map[string]string `json:"checked,omitempty"`
	Steps   []api.Step        `json:"steps,omitempty"`
	// Procedure is the procedure generation the steps run in place of the point's frozen one, which it declares
	// replaced (replacedProcedure); nil when they run the frozen one.
	Procedure  *api.StepProcedure `json:"procedure,omitempty"`
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Target is a beside's new store, recorded as soon as it exists.
	Target *statusTarget `json:"target,omitempty"`
	// Isolation is what the target's isolation checks showed, before any restore step ran.
	Isolation *RestoreIsolation `json:"isolation,omitempty"`
	// External is what a restore of an external point did at the points' maker.
	External *restoreExternal `json:"external,omitempty"`
	// ProcedureDigest and StepImage are what the steps ran with: the procedure's content digest (contentdigest) and
	// the platform image, recorded before the first step starts.
	ProcedureDigest string `json:"procedureDigest,omitempty"`
	StepImage       string `json:"stepImage,omitempty"`
	// AvoidedNodes are the nodes the fetch's server moved off because a step found no room beside it there
	// (server_placement.go).
	AvoidedNodes []string `json:"avoidedNodes,omitempty"`
}

// Succeeded is a procedure Restore's outcome condition: Unknown while it runs, False with the cause as soon as it is
// known (before the target is removed), True once a passing restore test's target is gone.
const Succeeded = "Succeeded"

func (s *restoreStatus) outcome(state metav1.ConditionStatus, reason, message string, generation int64, now time.Time) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type: Succeeded, Status: state, Reason: reason, Message: message, ObservedGeneration: generation, LastTransitionTime: metav1.NewTime(now),
	})
}

func (s restoreStatus) cause() string {
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); c != nil && c.Status == metav1.ConditionFalse {
		return c.Message
	}
	return ""
}

// profileSpec is a frozen target profile: its private services and the bindings restore and verify steps use.
type profileSpec struct {
	Services map[string]struct {
		ImageRef string `json:"imageRef"`
		// Kind is imageRef's: ClusterRecoveryService unless a namespaced profile says RecoveryService.
		Kind string `json:"kind"`
	} `json:"services"`
	Bindings map[string]struct {
		From      string `json:"from"`
		ConfigRef string `json:"configRef"`
	} `json:"bindings"`
}

// ServiceSpec is a ClusterRecoveryService or a RecoveryService: a private server of a recovery target.
type ServiceSpec struct {
	RuntimeRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"runtimeRef"`
	Port     int32  `json:"port"`
	DataPath string `json:"dataPath"`
	// WritablePaths are the directories besides DataPath that the server writes (a socket, its temporary files): each
	// gets an empty directory of its own, and the rest of its file system stays read-only.
	WritablePaths []string          `json:"writablePaths"`
	Credentials   []string          `json:"credentials"`
	Env           map[string]string `json:"env"`
	Readiness     struct {
		Exec    []string `json:"exec"`
		Timeout string   `json:"timeout"`
	} `json:"readiness"`
	Outputs map[string]struct {
		Value   *string           `json:"value"`
		Binding map[string]string `json:"binding"`
	} `json:"outputs"`
	// Resources bound the service's container; unset, ServiceResources apply.
	Resources *api.Resources `json:"resources"`
	// Storage is the size of the service's request-scoped volume; unset, the run volume's size applies.
	Storage string `json:"storage"`
	// Args are the arguments of its image's entrypoint, and Files directories of read-only files, which the kubelet
	// mounts into the Pod: from its credentials, or for a RecoveryService alone from a ConfigMap, a Secret or the
	// prepared secrets of its namespace.
	Args  []string      `json:"args"`
	Files []ServiceFile `json:"files"`
	// Certificates are a self-signed certificate of the service's host per name, generated per Restore beside its
	// credentials, and Containers further containers of its Pod (ServiceContainer).
	Certificates []string           `json:"certificates"`
	Containers   []ServiceContainer `json:"containers"`
}

// ServiceFile is a directory of a service's files: each key of one ConfigMap or Secret of its namespace, of the prepared
// secrets, or each item rendered from its credentials is a file of Path.
type ServiceFile struct {
	Path      string      `json:"path"`
	ConfigMap *FileSource `json:"configMap"`
	Secret    *FileSource `json:"secret"`
	// Prepared names secret outputs of the procedure's prepare steps, which exist only while the Restore's target does.
	Prepared *struct {
		Keys []string `json:"keys"`
	} `json:"prepared"`
	// Credentials are files rendered from the service's generated credentials and certificates and its host, each
	// item's template by its file name.
	Credentials *struct {
		Items map[string]string `json:"items"`
	} `json:"credentials"`
}

// FileSource names a ConfigMap or Secret and the keys a service mounts from it, never their contents.
type FileSource struct {
	Name string   `json:"name"`
	Keys []string `json:"keys"`
}

type restoreActions struct {
	Artifacts map[string]struct {
		Path string `json:"path"`
	} `json:"artifacts"`
	Actions struct {
		Restore []stepAction `json:"restore"`
		Verify  []stepAction `json:"verify"`
	} `json:"actions"`
}

type stepAction struct {
	Bind string `json:"bind"`
	// Outputs are the step's string outputs by name, files of /work it writes.
	Outputs map[string]json.RawMessage `json:"outputs"`
	Stdin   *struct {
		Artifact string `json:"artifact"`
	} `json:"stdin"`
}

// checkChain checks a delta point of a chained procedure (spec.chain) against the point before it in the repository:
// the point must start where that one ends; the first point the repository holds, with none before it (the chain's
// first, or the oldest a retention kept), starts where its capture said. A gap or an overlap fails the Restore before
// it fetches anything, whatever its mode.
func (r *Runner) checkChain(ctx context.Context, namespace, dataSet, point, site string, c enrollment.CaptureCatalog) error {
	var proc procedureSpec
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil || proc.Chain == nil {
		return err
	}
	if r.Chains == nil {
		return declaration(errors.New("the coordinator reads no chains: a chained procedure needs the broker"))
	}
	answer, err := r.Chains.Chain(ctx, namespace, dataSet, point, site)
	if err != nil {
		return err
	}
	if answer.Point == nil {
		return failure.Classed(failure.VerifyMismatch, errors.New("the repository names no chain of the point"))
	}
	if answer.Previous != nil && answer.Point.From != answer.Previous.To {
		return failure.Classed(failure.VerifyMismatch, fmt.Errorf("the delta point starts at %s, but the point before it ends at %s: a gap or an overlap in the chain", word(answer.Point.From), word(answer.Previous.To)))
	}
	return nil
}

func shortName(uid string, suffix string) string { return fmt.Sprintf("yk-%.12s-%s", uid, suffix) }

// ReconcileRestore makes the next move of one procedure Restore. A restore test (mode `drill`) fetches its point for
// its steps, starts the target profile's private services, runs the procedure's restore and verify steps through the
// dispatcher, then removes the target; a beside writes its point into a new store next to the live data
// (reconcileBeside), an into a final point into another existing store (reconcileInto).
func (r *Runner) ReconcileRestore(ctx context.Context, restore *unstructured.Unstructured) error {
	var spec restoreSpec
	var status restoreStatus
	if err := api.Decode(restore.Object, &spec, "spec"); err != nil {
		return err
	}
	if err := api.Decode(restore.Object, &status, "status"); err != nil {
		return err
	}
	if spec.DataSetRef.Name == "" || (spec.RecoveryPointRef.ID == "") != (spec.Mode == api.ModeInto) || api.RestoreFinished(status.Phase) || restore.GetDeletionTimestamp() != nil {
		return nil
	}
	ds, external, err := r.externalSet(ctx, restore.GetNamespace(), spec.DataSetRef.Name)
	if err != nil {
		return err
	}
	// decided before anything ends the restore test, so that its record says it
	if status.Phase == "" && personsDrill(restore, spec) {
		if status.OlderPoint, err = r.olderPoint(ctx, restore, spec, ds, external); err != nil {
			return err
		}
	}
	// a point someone else made restores as a copy at its maker, by its procedure's own actions
	if external {
		return r.reconcileExternal(ctx, restore, ds, spec, status)
	}
	// a stop ends a restore that has no outcome yet; one whose outcome is recorded only finishes its removal below, so a
	// late stop never hides why it failed
	if c := meta.FindStatusCondition(status.Conditions, Succeeded); spec.Stop != nil && (c == nil || c.Status == metav1.ConditionUnknown) {
		return r.stopRestore(ctx, restore, status, *spec.Stop)
	}
	if c := meta.FindStatusCondition(status.Conditions, Succeeded); c != nil && c.Status == metav1.ConditionFalse {
		// a recorded failure is final: a pass after a removal that failed only removes the target, it runs no step again
		cause := errors.New(c.Message)
		if failure.Known(c.Reason) {
			cause = failure.Classed(failure.Class(c.Reason), cause)
		}
		return r.finishRestore(ctx, restore, status, cause)
	}
	if spec.Mode == api.ModeInto {
		return r.reconcileInto(ctx, restore, spec, status)
	}
	if spec.Mode == api.ModeRecover {
		return r.reconcileRecover(ctx, restore, spec, status)
	}
	if spec.Mode != api.ModeDrill && spec.Mode != api.ModeBeside {
		return r.finishRestore(ctx, restore, status, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("mode %s of a procedure point is not available yet", spec.Mode)))
	}
	if status.Phase == "" {
		status.Phase = api.Running
		status.outcome(metav1.ConditionUnknown, "Running", "fetching the point", restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
	}
	declared, err := r.declarations(ctx, restore, spec)
	run, catalog := declared.Run, declared.Catalog
	if err != nil {
		if spec.Schedule.Site != "" {
			return r.copyUnread(ctx, restore, status, spec.Schedule.Site, err)
		}
		return r.restoreError(ctx, restore, status, fmt.Errorf("read the point's catalog: %w", err))
	}
	// a point restores into the data set of its identity, whichever registration of it took the point
	c, err := pointCatalog(catalog, spec.identity(restore.GetNamespace()))
	if err != nil {
		return r.finishRestore(ctx, restore, status, err)
	}
	if c, catalog, status.Procedure, err = r.replacedProcedure(ctx, c, catalog, run); err != nil {
		return r.restoreError(ctx, restore, status, err)
	}
	r.recordStepImage(restore, c, &status)
	if err := r.checkChain(ctx, restore.GetNamespace(), spec.DataSetRef.Name, spec.RecoveryPointRef.ID, spec.Schedule.Site, c); err != nil {
		if transient(err) {
			return r.restoreError(ctx, restore, status, err)
		}
		return r.finishRestore(ctx, restore, status, err)
	}
	if spec.Mode == api.ModeBeside {
		declared.Catalog = catalog
		return r.reconcileBeside(ctx, restore, spec, status, declared, c)
	}
	status.Backup, status.PointDataSetUID = run, string(c.DataSet.GetUID())
	if err := r.ensureRunVolume(ctx, restore); err != nil {
		return err
	}
	if err := r.ensureClaimAccount(ctx, restore.GetNamespace(), StepServiceAccount); err != nil {
		return err
	}
	declared.Catalog = catalog
	if done, err := r.drillPoint(ctx, restore, spec, c, declared, &status); err != nil || !done {
		return r.restoreError(ctx, restore, status, err)
	}
	return r.finishRestore(ctx, restore, status, nil)
}

// drillPoint restores a fetched point into its private target and verifies it there, as a restore test does: the fetch
// beside the target, which needs nothing of the point, the target's key material and services, then each restore and
// verify step in order once both are there. It reports whether every step finished; a move that is not finished ends
// the pass.
func (r *Runner) drillPoint(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, c enrollment.CaptureCatalog, declared PointDeclarations,
	status *restoreStatus) (bool, error) {
	catalog := declared.Catalog
	fetched, err := r.fetchPoint(ctx, restore, c, spec.DataSetRef.Name, spec.RecoveryPointRef.ID, len(declared.Evidence), status)
	if err != nil {
		return false, err
	}
	prepared, done, err := r.prepareTarget(ctx, restore, c, catalog, spec, status)
	if err != nil || !done {
		return false, err
	}
	outputs, done, err := r.startTarget(ctx, restore, c, prepared, status)
	if err != nil || !done || !fetched {
		return false, err
	}
	var proc restoreActions
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return false, err
	}
	for _, phase := range []struct {
		name    string
		actions []stepAction
	}{{"restore", proc.Actions.Restore}, {"verify", proc.Actions.Verify}} {
		groups, err := phaseGroups(c, phase.name, StepServiceAccount)
		if err != nil {
			return false, err
		}
		for _, g := range groups {
			done, err := r.restoreGroup(ctx, restore, c, catalog, proc, spec, declared, outputs, phase.name, g, phase.actions, status)
			if err != nil || !done {
				return false, err
			}
		}
	}
	// a restore that wrote nothing of its point says so (spec.restoredCount)
	if output := api.RestoredCountOutput(c.Procedure); api.NothingRestored(output, status.Checked) {
		status.Nothing = fmt.Sprintf("restored nothing: %s reported 0 objects", countingStep(proc, output))
	}
	return true, nil
}

// countingStep is the label of the restore or verify step that declares output, restore-<n> or verify-<n>.
func countingStep(proc restoreActions, output string) string {
	for _, phase := range []struct {
		name    string
		actions []stepAction
	}{{"restore", proc.Actions.Restore}, {"verify", proc.Actions.Verify}} {
		for i, a := range phase.actions {
			if _, ok := a.Outputs[output]; ok {
				return fmt.Sprintf("%s-%d", phase.name, i+1)
			}
		}
	}
	return "the procedure's " + output
}

// restoreError ends the pass: a transient error or an unfinished move is retried, anything else fails the Restore.
func (r *Runner) restoreError(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus, err error) error {
	if err == nil {
		return r.writeRestore(ctx, restore, status)
	}
	if transient(err) {
		return err
	}
	return r.finishRestore(ctx, restore, status, err)
}

// setStepReplacements records on a step the runtime it runs in place of its frozen one and the procedure generation
// whose action it runs in place of the frozen one (status.Procedure); nil leaves the step as it is.
func setStepReplacements(status *restoreStatus, name string, ran *api.StepRuntime) {
	for i := range status.Steps {
		if status.Steps[i].Name != name {
			continue
		}
		if ran != nil {
			status.Steps[i].Runtime = ran
		}
		if status.Procedure != nil {
			status.Steps[i].Procedure = status.Procedure
		}
	}
}

func setStep(status *restoreStatus, name, state, message string, now time.Time) {
	t := metav1.NewTime(now)
	i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name })
	if i < 0 {
		status.Steps = append(status.Steps, api.Step{Name: name, State: state, Started: &t, Message: message})
		return
	}
	s := &status.Steps[i]
	s.State, s.Message = state, message
	if state != api.Running && s.Finished == nil {
		s.Finished = &t
	}
}

func stepState(status restoreStatus, name string) string {
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name }); i >= 0 {
		return status.Steps[i].State
	}
	return ""
}

// failStep ends a step as failed with the class of its failure, and returns its failure classed.
func failStep(status *restoreStatus, name string, class failure.Class, cause error, now time.Time) error {
	setStep(status, name, api.Failed, cause.Error(), now)
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name }); i >= 0 {
		status.Steps[i].Reason = string(class)
	}
	return failure.Classed(class, fmt.Errorf("%s: %w", name, cause))
}

// stepReasonOf is a step's recorded class.
func stepReasonOf(status restoreStatus, name string) string {
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name }); i >= 0 {
		return status.Steps[i].Reason
	}
	return ""
}

// stepAttempts are a step's recorded attempts.
func stepAttempts(status restoreStatus, name string) []api.Attempt {
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name }); i >= 0 {
		return status.Steps[i].Attempts
	}
	return nil
}

// setAttempts records a step's attempts; the step exists.
func setAttempts(status *restoreStatus, name string, attempts []api.Attempt) {
	if i := slices.IndexFunc(status.Steps, func(s api.Step) bool { return s.Name == name }); i >= 0 {
		status.Steps[i].Attempts = attempts
	}
}

// fetchPoint runs the fetch Job, which checks the point against its file list and restores the files a capture step
// wrote into /point itself onto the run volume, then serves the point's artifacts to the steps (worker.ServeRestore);
// its report must name the point and as many files as the list.
func (r *Runner) fetchPoint(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, dataSet, point string, files int, status *restoreStatus) (bool, error) {
	ns := restore.GetNamespace()
	name := shortName(string(restore.GetUID()), "fetch")
	if err := r.ensureAccount(ctx, ns, FetchAccount); err != nil {
		return false, err
	}
	want, err := FetchJob{
		Namespace: ns, Name: name, Owner: owner(restore), PlatformImage: r.platformImageOf(restore), Broker: r.Broker,
		// it serves while every step of the Restore may run
		DataSet: dataSet, Point: point, Site: requestOf(restore).Schedule.Site, RunVolumeClaim: runVolumeName(restore), Deadline: r.StepDeadline * time.Duration(1+restoreSteps(c)),
		// a Restore that writes a store people use checks the whole point before its first step, so it never writes
		// part of a point found broken; a restore test's private target streams in one pass
		VerifyArtifacts: requestOf(restore).Mode != api.ModeDrill,
		Resources:       r.transferResources(),
		Labels:          map[string]string{api.Key("run"): string(restore.GetUID()), api.Key("step"): "fetch", "app.kubernetes.io/name": FetchAccount},
	}.Build()
	if err != nil {
		return false, err
	}
	// the fetch serves the steps, which run on its node: it lands where their volumes can be attached together
	if _, err := r.Kube.BatchV1().Jobs(ns).Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
		nodes, err := r.restoreNodes(ctx, restore, c, *status)
		if isUnplaceable(err) {
			return false, failStep(status, "fetch", failure.InvalidDeclaration, err, r.Now())
		}
		if err != nil {
			return false, err
		}
		want.Spec.Template.Spec.Affinity = requireNodes(avoidNodes(nodes, status.AvoidedNodes))
	} else if err != nil {
		return false, err
	}
	job, err := r.createOrGetJob(ctx, want, restore.GetUID())
	if err != nil {
		return false, err
	}
	// a fetch that moves is gone before it starts again; a step that finds no room beside it moves it
	if job.DeletionTimestamp != nil {
		return false, nil
	}
	node, err := r.serverPlacement(ctx, restore, name, fetchStep, status.AvoidedNodes)
	if failure.ClassOf(err) == failure.Unschedulable {
		return false, failStep(status, "fetch", failure.Unschedulable, err, r.Now())
	}
	if err != nil {
		return false, err
	}
	if node != "" {
		status.AvoidedNodes = append(status.AvoidedNodes, node)
		if err := r.writeRestore(ctx, restore, *status); err != nil {
			return false, err
		}
		return false, r.moveServer(ctx, ns, name)
	}
	if stepState(*status, "fetch") == "" {
		setStep(status, "fetch", api.Running, "", r.Now())
	}
	pods, attempts, err := r.jobAttempts(ctx, job, stepAttempts(*status, "fetch"))
	if err != nil {
		return false, err
	}
	setAttempts(status, "fetch", attempts)
	// the fetch ends with its init container; its Pod then serves the point's artifacts to the steps until the
	// Restore ends, and a server that fails fails the Restore
	_, failed := jobDone(job)
	if !failed && !containerEnded(pods, "fetch") {
		return false, nil
	}
	report, err := reportOf(pods, "fetch")
	var fetched struct {
		Point string `json:"point"`
		Files int    `json:"files"`
	}
	if err != nil || !containerSucceeded(pods, "fetch") || report.Error != "" || json.Unmarshal(report.Result, &fetched) != nil {
		class := stepClass(job, attempts, report.Class, failure.PlatformError)
		return false, failStep(status, "fetch", class, errors.New(cmpOrError(report.Error, err, "the fetch Job failed")), r.Now())
	}
	if failed {
		served := r.serverFailure(ctx, job, "serve")
		return false, failStep(status, "fetch", classOf(served, failure.PlatformError), served, r.Now())
	}
	if fetched.Point != point || fetched.Files != files {
		cause := fmt.Errorf("the fetch restored point %s with %d files, not point %s with %d", fetched.Point, fetched.Files, point, files)
		return false, failStep(status, "fetch", failure.VerifyMismatch, cause, r.Now())
	}
	if stepState(*status, "fetch") != api.Succeeded {
		setStep(status, "fetch", api.Succeeded, fmt.Sprintf("%d files checked", fetched.Files), r.Now())
	}
	return true, nil
}

func cmpOrError(message string, err error, fallback string) string {
	switch {
	case message != "":
		return message
	case err != nil:
		return err.Error()
	}
	return fallback
}

func jobDone(job *batch.Job) (finished, failed bool) {
	done, succeeded := jobEnded(job)
	return done, done && !succeeded
}

func (r *Runner) ensureAccount(ctx context.Context, ns, name string) error {
	no := false
	_, _, err := getOrCreate(ctx, r.Kube.CoreV1().ServiceAccounts(ns), &core.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{api.Key("component"): name}}, AutomountServiceAccountToken: &no,
	})
	return err
}

// targetOutputs are a started target's outputs: scalar values by "<service>.<output>" and the Secrets that hold the
// binding outputs, by the same key.
type targetOutputs struct {
	Values  map[string]string
	Secrets map[string]targetSecret
}

type targetSecret struct {
	Name string
	Keys []string
}

// startTarget starts every private service of the frozen target profile and waits until each is ready.
func (r *Runner) startTarget(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, prepared map[string]PreparedSecret, status *restoreStatus) (targetOutputs, bool, error) {
	var profile profileSpec
	out := targetOutputs{Values: map[string]string{}, Secrets: map[string]targetSecret{}}
	if err := api.Decode(c.Profile.Object, &profile, "spec"); err != nil {
		return out, false, err
	}
	if len(profile.Services) == 0 {
		// a procedure whose restore and verify steps work on the run volume alone starts no target
		return out, true, nil
	}
	if stepState(*status, "target") == "" {
		setStep(status, "target", api.Running, "", r.Now())
	}
	if err := r.ensureAccount(ctx, restore.GetNamespace(), TargetAccount); err != nil {
		return out, false, err
	}
	ready := true
	for _, name := range slices.Sorted(maps.Keys(profile.Services)) {
		declared := profile.Services[name]
		ref := enrollment.ServiceRef{Kind: enrollment.ServiceKind(declared.Kind), Name: declared.ImageRef}
		up, err := r.startService(ctx, restore, c, name, ref, prepared, &out, status)
		if err != nil {
			if transient(err) {
				return out, false, err // the next pass starts the service again
			}
			// the service's own failure decides; only a list that may succeed on the next pass holds it back
			if listErr := r.targetAttempts(ctx, restore, status); listErr != nil && transient(listErr) {
				return out, false, listErr
			}
			class := targetClass(err, stepAttempts(*status, "target"), shortName(string(restore.GetUID()), "target-"+name))
			return out, false, failStep(status, "target", class, err, r.Now())
		}
		ready = ready && up
	}
	if err := r.targetAttempts(ctx, restore, status); err != nil {
		return out, false, err
	}
	if ready && stepState(*status, "target") != api.Succeeded {
		// every service is ready, so every one's check passed
		isolated(status)
		setStep(status, "target", api.Succeeded, fmt.Sprintf("%d services ready; %s", len(profile.Services), status.Isolation.Message), r.Now())
	}
	return out, ready, nil
}

// targetAttempts records the target's service Pods as the attempts of its step.
func (r *Runner) targetAttempts(ctx context.Context, restore *unstructured.Unstructured, status *restoreStatus) error {
	selector := metav1.ListOptions{LabelSelector: api.Key("run") + "=" + string(restore.GetUID()) + "," + api.Key("target")}
	pods, err := r.Kube.CoreV1().Pods(restore.GetNamespace()).List(ctx, selector)
	if err != nil {
		return err
	}
	setAttempts(status, "target", mergeAttempts(stepAttempts(*status, "target"), pods.Items))
	return nil
}

// ExpandTemplate replaces each $(name) of s with values[name]; an unknown or unclosed name is an error.
func ExpandTemplate(s string, values map[string]string) (string, error) {
	var b strings.Builder
	for {
		before, after, found := strings.Cut(s, "$(")
		b.WriteString(before)
		if !found {
			return b.String(), nil
		}
		key, rest, closed := strings.Cut(after, ")")
		v, ok := values[key]
		if !closed || !ok {
			return "", fmt.Errorf("unknown value $(%s)", key)
		}
		b.WriteString(v)
		s = rest
	}
}

// startService starts one private service: its generated credentials, its request-scoped volume, its Pod and its
// Service, and once the Pod is ready, its outputs.
func (r *Runner) startService(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, name string, ref enrollment.ServiceRef,
	prepared map[string]PreparedSecret, out *targetOutputs, status *restoreStatus) (bool, error) {
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	obj, err := r.recoveryService(ctx, c, ns, ref)
	if err != nil {
		return false, declaration(err)
	}
	var svc ServiceSpec
	if err := api.Decode(obj.Object, &svc, "spec"); err != nil {
		return false, declaration(err)
	}
	if err := CheckServiceParts(ref.Kind, svc); err != nil {
		return false, declaration(fmt.Errorf("recovery service %s: %w", ref.Name, err))
	}
	server, err := r.serviceRuntime(ctx, c, ns, ref.Kind, svc)
	if err != nil {
		return false, declaration(err)
	}
	further := make([]serviceRunner, len(svc.Containers))
	for i, sc := range svc.Containers {
		if further[i], err = r.serviceRuntime(ctx, c, ns, ref.Kind, ServiceSpec{RuntimeRef: sc.RuntimeRef}); err != nil {
			return false, declaration(fmt.Errorf("further container %s: %w", sc.Name, err))
		}
	}
	size, err := r.serviceVolume(svc)
	if err != nil {
		return false, declaration(err)
	}
	base := shortName(uid, "target-"+name)
	labels := map[string]string{api.Key("run"): uid, api.Key("target"): name, "app.kubernetes.io/name": TargetAccount}
	ownedBy := []metav1.OwnerReference{owner(restore)}
	host := base + "." + ns + ".svc"
	credentials, err := r.ensureCredentials(ctx, ns, base+"-credentials", svc.Credentials, labels, ownedBy,
		certificates{names: svc.Certificates, hosts: []string{host, base, base + "." + ns, "localhost"}, now: r.Now()})
	if err != nil {
		return false, err
	}
	values := map[string]string{"service.host": host}
	for k, v := range credentials {
		values["credentials."+k] = v
	}
	if files, err := credentialFiles(svc, values); err != nil {
		return false, declaration(err)
	} else if len(files) > 0 {
		if err := r.ensureSecret(ctx, ns, base+"-files", files, labels, ownedBy); err != nil {
			return false, err
		}
	}
	pvc := &core.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: base, Namespace: ns, Labels: labels, OwnerReferences: ownedBy},
		Spec: core.PersistentVolumeClaimSpec{
			AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
			Resources:   core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: size}},
		},
	}
	if r.StorageClass != "" {
		pvc.Spec.StorageClassName = &r.StorageClass
	}
	if _, _, err := getOrCreate(ctx, r.Kube.CoreV1().PersistentVolumeClaims(ns), pvc); err != nil {
		return false, err
	}
	pods := r.Kube.CoreV1().Pods(ns)
	live, err := pods.Get(ctx, base, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		// the check's addresses are resolved for the Pod that is created, never on a later pass
		check, checkErr := r.isolationContainer(ctx, r.platformImageOf(restore))
		if checkErr != nil {
			return false, checkErr
		}
		pod, podErr := servicePod(svc, base, ns, server, further, check, prepared, labels, ownedBy)
		if podErr != nil {
			return false, declaration(podErr)
		}
		pod.Spec.PriorityClassName = r.WorkloadPriorityClassName
		live, _, err = getOrCreate(ctx, pods, pod)
	}
	if err != nil {
		return false, err
	}
	service := &core.Service{
		ObjectMeta: metav1.ObjectMeta{Name: base, Namespace: ns, Labels: labels, OwnerReferences: ownedBy},
		Spec:       core.ServiceSpec{Selector: labels, Ports: []core.ServicePort{{Name: "service", Port: svc.Port, TargetPort: intstr.FromInt32(svc.Port)}}},
	}
	if _, _, err := getOrCreate(ctx, r.Kube.CoreV1().Services(ns), service); err != nil {
		return false, err
	}
	// the target must show its isolation before anything else of it counts
	if err := checkIsolation(live, name, status); err != nil {
		return false, err
	}
	if live.Status.Phase == core.PodFailed || live.Status.Phase == core.PodSucceeded {
		return false, failure.Classed(failure.ToolFailed, fmt.Errorf("recovery service %s stopped", name))
	}
	// the Pod never restarts a container, so one that ended stopped the service, even while a further container keeps
	// the Pod running
	for _, c := range live.Status.ContainerStatuses {
		if t := c.State.Terminated; t != nil {
			return false, failure.Classed(failure.ToolFailed, fmt.Errorf("recovery service %s stopped: its container %s ended (%s, exit code %d)", name, c.Name, t.Reason, t.ExitCode))
		}
	}
	ready := slices.ContainsFunc(live.Status.Conditions, func(c core.PodCondition) bool { return c.Type == core.PodReady && c.Status == core.ConditionTrue })
	if !ready {
		timeout, err := time.ParseDuration(svc.Readiness.Timeout)
		if err == nil && r.Now().Sub(live.CreationTimestamp.Time) > timeout {
			return false, failure.Classed(failure.Timeout, fmt.Errorf("recovery service %s was not ready within %s", name, timeout))
		}
		return false, nil
	}
	for _, o := range slices.Sorted(maps.Keys(svc.Outputs)) {
		output := svc.Outputs[o]
		key := name + "." + o
		switch {
		case output.Value != nil:
			v, err := ExpandTemplate(*output.Value, values)
			if err != nil {
				return false, declaration(err)
			}
			out.Values[key] = v
		case output.Binding != nil:
			data := map[string][]byte{}
			for k, t := range output.Binding {
				v, err := ExpandTemplate(t, values)
				if err != nil {
					return false, declaration(err)
				}
				data[k] = []byte(v)
			}
			secret := base + "-" + strings.ToLower(o)
			if err := r.ensureSecret(ctx, ns, secret, data, labels, ownedBy); err != nil {
				return false, err
			}
			out.Secrets[key] = targetSecret{Name: secret, Keys: slices.Sorted(maps.Keys(data))}
		}
	}
	return true, nil
}

// recoveryService is the recovery service a target names, as the point's catalog froze it: a ClusterRecoveryService or
// a RecoveryService of the Restore's namespace. A catalog frozen before recovery services were frozen has none, and the
// live declaration serves.
func (r *Runner) recoveryService(ctx context.Context, c enrollment.CaptureCatalog, ns string, ref enrollment.ServiceRef) (*unstructured.Unstructured, error) {
	if c.RecoveryServices == nil {
		var obj *unstructured.Unstructured
		var err error
		switch ref.Kind {
		case "ClusterRecoveryService":
			obj, err = r.Platform.Resource(RecoveryServices).Get(ctx, ref.Name, metav1.GetOptions{})
		case "RecoveryService":
			obj, err = r.Platform.Resource(NamespacedRecoveryServices).Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
		default:
			err = fmt.Errorf("unknown kind %q", ref.Kind)
		}
		if err != nil {
			return nil, fmt.Errorf("recovery service %s: %w", ref.Name, err)
		}
		return obj, nil
	}
	for _, obj := range c.RecoveryServices {
		if obj != nil && obj.GetKind() == ref.Kind && obj.GetName() == ref.Name && (ref.Kind != "RecoveryService" || obj.GetNamespace() == ns) {
			return obj, nil
		}
	}
	return nil, fmt.Errorf("the point's catalog froze no %s %s", ref.Kind, ref.Name)
}

// serviceImage is the image of the runtime a recovery service of kind runs: as the point's catalog froze it, unless the
// live runtime of its kind and name declares that image replaced, else (a point frozen before services' runtimes were)
// the live ClusterBackupRuntime, or BackupRuntime of the namespace.
func (r *Runner) serviceImage(ctx context.Context, c enrollment.CaptureCatalog, ns, kind string, svc ServiceSpec) (string, error) {
	rt, err := r.serviceRuntime(ctx, c, ns, kind, svc)
	return rt.Image, err
}

// serviceRunner is how a recovery service's container runs: its runtime's image by digest and the capabilities the
// runtime adds.
type serviceRunner struct {
	Image        string
	Capabilities []string
}

// serviceRuntime is the runtime a recovery service of kind runs, as serviceImage resolves it: its image and the
// capabilities it adds.
func (r *Runner) serviceRuntime(ctx context.Context, c enrollment.CaptureCatalog, ns, kind string, svc ServiceSpec) (serviceRunner, error) {
	ref := svc.RuntimeRef
	if ref.Name == "" {
		return serviceRunner{}, errors.New("a recovery service names its runtime")
	}
	if err := enrollment.ServiceRuntimeAllowed(kind, ref.Kind); err != nil {
		return serviceRunner{}, err
	}
	runtimeNS := ns
	if ref.Kind == "ClusterBackupRuntime" {
		runtimeNS = ""
	}
	var rt *unstructured.Unstructured
	for _, frozen := range c.Runtimes {
		if frozen != nil && frozen.GetKind() == ref.Kind && frozen.GetName() == ref.Name && frozen.GetNamespace() == runtimeNS {
			rt = frozen
		}
	}
	if rt != nil {
		// the live runtime that declares the frozen image replaced, as for the point's steps
		replacements, err := r.runtimeReplacements(ctx, enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{rt}})
		if err != nil {
			return serviceRunner{}, err
		}
		for key, rp := range replacements {
			if key.Kind == rt.GetKind() && key.Name == rt.GetName() && key.Namespace == rt.GetNamespace() && rp.Runtime != nil {
				rt = rp.Runtime
			}
		}
	}
	if rt == nil {
		var err error
		if ref.Kind == "ClusterBackupRuntime" {
			rt, err = r.Platform.Resource(Runtimes).Get(ctx, ref.Name, metav1.GetOptions{})
		} else {
			rt, err = r.Platform.Resource(NamespacedRuntimes).Namespace(ns).Get(ctx, ref.Name, metav1.GetOptions{})
		}
		if err != nil {
			return serviceRunner{}, err
		}
	}
	var spec struct {
		Image struct {
			Digest string `json:"digest"`
		} `json:"image"`
		Files        any      `json:"files"`
		Capabilities []string `json:"capabilities"`
	}
	if err := api.Decode(rt.Object, &spec, "spec"); err != nil {
		return serviceRunner{}, err
	}
	if spec.Files != nil {
		return serviceRunner{}, fmt.Errorf("the recovery service's runtime %s adds files, which only procedure steps take: a service runs its image alone", ref.Name)
	}
	if !digestPattern.MatchString(spec.Image.Digest) {
		return serviceRunner{}, errors.New("the recovery service's runtime names no registry source")
	}
	registry, err := pullRegistry(ctx, rt, spec.Image.Digest, r.liveDeclaration)
	if err != nil {
		return serviceRunner{}, err
	}
	if registry == "" {
		return serviceRunner{}, errors.New("the recovery service's runtime names no registry source")
	}
	return serviceRunner{Image: registry + "@" + spec.Image.Digest, Capabilities: spec.Capabilities}, nil
}

// servicePod is a private service's Pod: no API token, no privilege, credentials from its Secret, data on its volume,
// and the platform's isolation check as its first init container, so the service starts only in a target that showed
// it reaches nothing.
func servicePod(svc ServiceSpec, name, ns string, server serviceRunner, further []serviceRunner, check core.Container, prepared map[string]PreparedSecret, labels map[string]string, ownedBy []metav1.OwnerReference) (*core.Pod, error) {
	if svc.Port < 1 || !strings.HasPrefix(svc.DataPath, "/") || len(svc.Readiness.Exec) == 0 {
		return nil, errors.New("a recovery service needs a port, an absolute data path and a readiness command")
	}
	if len(svc.Containers) > 4 || len(further) != len(svc.Containers) {
		return nil, errors.New("a recovery service runs at most 4 further containers, each in its runtime's image")
	}
	bounds := ServiceResources
	if svc.Resources != nil {
		var err error
		if bounds, err = svc.Resources.Requirements(); err != nil {
			return nil, fmt.Errorf("the recovery service's resources: %w", err)
		}
	}
	// the data volume and the file directories, which every container of the Pod mounts
	shared := []core.VolumeMount{{Name: "data", MountPath: svc.DataPath}}
	volumes := []core.Volume{{Name: "data", VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: name}}}}
	taken := map[string]bool{svc.DataPath: true}
	distinct := func(p string) bool {
		ok := strings.HasPrefix(p, "/") && path.Clean(p) == p && p != "/" && !taken[p]
		taken[p] = true
		return ok
	}
	writable := func(container string, paths []string) ([]core.VolumeMount, error) {
		var mounts []core.VolumeMount
		for i, p := range paths {
			if !distinct(p) || i >= 8 {
				return nil, fmt.Errorf("writable path %q is no distinct absolute directory", p)
			}
			volume := fmt.Sprintf("writable-%d", i)
			if container != "" {
				volume = fmt.Sprintf("%s-writable-%d", container, i)
			}
			mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: p})
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}})
		}
		return mounts, nil
	}
	own, err := writable("", svc.WritablePaths)
	if err != nil {
		return nil, err
	}
	if len(svc.Files) > 8 {
		return nil, errors.New("a recovery service mounts at most 8 file directories")
	}
	for i, f := range svc.Files {
		if !distinct(f.Path) {
			return nil, fmt.Errorf("file directory %q is no distinct absolute directory", f.Path)
		}
		source, err := fileSource(f, i, name, prepared)
		if err != nil {
			return nil, fmt.Errorf("file directory %s: %w", f.Path, err)
		}
		volume := fmt.Sprintf("files-%d", i)
		shared = append(shared, core.VolumeMount{Name: volume, MountPath: f.Path, ReadOnly: true})
		volumes = append(volumes, core.Volume{Name: volume, VolumeSource: source})
	}
	for _, a := range svc.Args {
		if strings.Contains(a, "$(") {
			return nil, fmt.Errorf("argument %q is not literal", a)
		}
	}
	declared := CredentialKeys(svc)
	env, err := serviceEnv(svc.Env, name+"-credentials", declared)
	if err != nil {
		return nil, err
	}
	containers := []core.Container{{
		Name: "service", Image: server.Image, Args: slices.Clone(svc.Args), Env: env,
		Ports:           []core.ContainerPort{{Name: "service", ContainerPort: svc.Port}},
		ReadinessProbe:  &core.Probe{ProbeHandler: core.ProbeHandler{Exec: &core.ExecAction{Command: svc.Readiness.Exec}}, PeriodSeconds: 3, FailureThreshold: 3},
		SecurityContext: ContainerSecurity(0, server.Capabilities),
		Resources:       bounds,
		VolumeMounts:    append(slices.Clone(shared), own...),
	}}
	for i, sc := range svc.Containers {
		if len(validation.IsDNS1123Label(sc.Name)) != 0 || sc.Name == "service" || slices.ContainsFunc(containers, func(c core.Container) bool { return c.Name == sc.Name }) {
			return nil, fmt.Errorf("further container %q is named no distinct DNS label other than service", sc.Name)
		}
		for _, a := range sc.Args {
			if strings.Contains(a, "$(") {
				return nil, fmt.Errorf("further container %s: argument %q is not literal", sc.Name, a)
			}
		}
		mounts, err := writable(sc.Name, sc.WritablePaths)
		if err != nil {
			return nil, fmt.Errorf("further container %s: %w", sc.Name, err)
		}
		env, err := serviceEnv(sc.Env, name+"-credentials", declared)
		if err != nil {
			return nil, fmt.Errorf("further container %s: %w", sc.Name, err)
		}
		size := ServiceResources
		if sc.Resources != nil {
			if size, err = sc.Resources.Requirements(); err != nil {
				return nil, fmt.Errorf("further container %s's resources: %w", sc.Name, err)
			}
		}
		containers = append(containers, core.Container{
			Name: sc.Name, Image: further[i].Image, Args: slices.Clone(sc.Args), Env: env,
			SecurityContext: ContainerSecurity(0, further[i].Capabilities), Resources: size, VolumeMounts: append(slices.Clone(shared), mounts...),
		})
	}
	yes, no := true, false
	user := StepUser
	return &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: maps.Clone(labels), OwnerReferences: ownedBy},
		Spec: core.PodSpec{
			ServiceAccountName: TargetAccount, AutomountServiceAccountToken: &no, EnableServiceLinks: &no, RestartPolicy: core.RestartPolicyNever,
			SecurityContext: &core.PodSecurityContext{
				RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
				SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
			},
			InitContainers: []core.Container{check},
			Containers:     containers,
			Volumes:        volumes,
		},
	}, nil
}

// fileSource is the volume of a file directory: exactly the named keys of one ConfigMap or Secret of the namespace, of
// the Restore's prepared secrets, or the files rendered from the service's credentials, each a file of its own,
// readable by the service's group only. A missing object or key
// keeps the Pod from starting.
func fileSource(f ServiceFile, index int, service string, prepared map[string]PreparedSecret) (core.VolumeSource, error) {
	sources := 0
	for _, set := range []bool{f.ConfigMap != nil, f.Secret != nil, f.Prepared != nil, f.Credentials != nil} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return core.VolumeSource{}, errors.New("names one ConfigMap, one Secret, the prepared secrets or the service's credentials")
	}
	if f.Prepared != nil {
		return preparedSource(f.Prepared.Keys, prepared)
	}
	if f.Credentials != nil {
		return credentialFileSource(f, index, service)
	}
	src := f.ConfigMap
	if src == nil {
		src = f.Secret
	}
	if len(validation.IsDNS1123Subdomain(src.Name)) != 0 || len(src.Keys) == 0 || len(src.Keys) > 16 {
		return core.VolumeSource{}, errors.New("names an object and between 1 and 16 keys")
	}
	items := make([]core.KeyToPath, 0, len(src.Keys))
	for _, k := range slices.Sorted(slices.Values(src.Keys)) {
		if len(validation.IsConfigMapKey(k)) != 0 || k == "." || k == ".." {
			return core.VolumeSource{}, fmt.Errorf("key %q names no file", k)
		}
		items = append(items, core.KeyToPath{Key: k, Path: k})
	}
	mode, no := int32(0o440), false
	if f.Secret != nil {
		return core.VolumeSource{Secret: &core.SecretVolumeSource{SecretName: src.Name, Items: items, DefaultMode: &mode, Optional: &no}}, nil
	}
	return core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{LocalObjectReference: core.LocalObjectReference{Name: src.Name}, Items: items, DefaultMode: &mode, Optional: &no}}, nil
}

// preparedSource projects the named prepared secrets, each from the Secret of the prepare step that wrote it.
func preparedSource(keys []string, prepared map[string]PreparedSecret) (core.VolumeSource, error) {
	if len(keys) == 0 || len(keys) > 16 {
		return core.VolumeSource{}, errors.New("names between 1 and 16 prepared secrets")
	}
	bySecret := map[string][]core.KeyToPath{}
	for _, k := range slices.Sorted(slices.Values(keys)) {
		p, ok := prepared[k]
		if !ok {
			return core.VolumeSource{}, fmt.Errorf("no prepare step writes the secret %q", k)
		}
		bySecret[p.Name] = append(bySecret[p.Name], core.KeyToPath{Key: k, Path: k})
	}
	mode, no := int32(0o440), false
	projected := &core.ProjectedVolumeSource{DefaultMode: &mode}
	for _, name := range slices.Sorted(maps.Keys(bySecret)) {
		projected.Sources = append(projected.Sources, core.VolumeProjection{Secret: &core.SecretProjection{
			LocalObjectReference: core.LocalObjectReference{Name: name}, Items: bySecret[name], Optional: &no,
		}})
	}
	return core.VolumeSource{Projected: projected}, nil
}

// ensureCredentials generates a service's credentials once per Restore and reads them back on every later pass.
func (r *Runner) ensureCredentials(ctx context.Context, ns, name string, keys []string, labels map[string]string, ownedBy []metav1.OwnerReference, certs certificates) (map[string]string, error) {
	secrets := r.Kube.CoreV1().Secrets(ns)
	existing, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		data := map[string][]byte{}
		for _, k := range keys {
			data[k] = []byte(rand.Text())
		}
		if err := certs.generate(data); err != nil {
			return nil, err
		}
		yes := true
		existing, err = secrets.Create(ctx, &core.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, OwnerReferences: ownedBy},
			Immutable:  &yes, Type: core.SecretTypeOpaque, Data: data,
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			existing, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, k := range append(slices.Clone(keys), certs.keys()...) {
		v, ok := existing.Data[k]
		if !ok {
			return nil, fmt.Errorf("credentials %s lack %s", name, k)
		}
		out[k] = string(v)
	}
	return out, nil
}

func (r *Runner) ensureSecret(ctx context.Context, ns, name string, data map[string][]byte, labels map[string]string, ownedBy []metav1.OwnerReference) error {
	yes := true
	_, _, err := getOrCreate(ctx, r.Kube.CoreV1().Secrets(ns), &core.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels, OwnerReferences: ownedBy},
		Immutable:  &yes, Type: core.SecretTypeOpaque, Data: data,
	})
	return err
}

// restoreGroup releases and observes one group of restore or verify steps in one Job, bound to the target through its
// profile: steps of one binding (groupSteps).
func (r *Runner) restoreGroup(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, catalog []byte, proc restoreActions,
	spec restoreSpec, declared PointDeclarations, outputs targetOutputs, phase string, g stepGroupRange, actions []stepAction, status *restoreStatus) (bool, error) {
	var profile profileSpec
	if err := api.Decode(c.Profile.Object, &profile, "spec"); err != nil {
		return false, err
	}
	evidence := declared.Evidence
	scalars := PointOutputScalars(declared.Outputs)
	for b, binding := range profile.Bindings {
		if v, ok := outputs.Values[binding.From]; ok {
			scalars["target."+b] = v
		}
	}
	var binding *Binding
	var inherit []string
	binds := make([]string, 0, g.End-g.Start)
	for _, a := range actions[g.Start:g.End] {
		binds = append(binds, a.Bind)
	}
	if bind := cmp.Or(binds...); bind != "" {
		b, ok := profile.Bindings[bind]
		secret, found := outputs.Secrets[b.From]
		if !ok || !found || b.ConfigRef == "" {
			return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("binding %s names no target connection", bind))
		}
		obj, err := r.Platform.Resource(Formats).Get(ctx, b.ConfigRef, metav1.GetOptions{})
		if err != nil {
			return false, declaration(fmt.Errorf("binding format %s: %w", b.ConfigRef, err))
		}
		var format Format
		if err := api.Decode(obj.Object, &format, "spec"); err != nil {
			return false, err
		}
		binding = &Binding{Name: bind, Secret: secret.Name, Keys: secret.Keys, Env: format.Env}
		inherit = slices.Sorted(maps.Keys(format.Env))
	}
	release := stepRelease{
		Owner: restore, Name: shortName(string(restore.GetUID()), fmt.Sprintf("%s%d", phase[:1], g.Start+1)), RunVolume: runVolumeName(restore), Binding: binding,
	}
	for i := g.Start; i < g.End; i++ {
		action, index := actions[i], i+1
		request := map[string]any{"phase": phase, "stepIndex": index, "runID": string(restore.GetUID()), "timeout": r.StepDeadline.String(), "recoveryPointID": spec.RecoveryPointRef.ID}
		if len(scalars) > 0 {
			request["scalars"] = scalars
		}
		if action.Stdin != nil {
			artifact := proc.Artifacts[action.Stdin.Artifact]
			i := slices.IndexFunc(evidence, func(e procedure.Input) bool { return e.Path == artifact.Path })
			if i < 0 {
				return false, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point holds no evidence of %s", artifact.Path))
			}
			request["fileEvidence"] = map[string]any{action.Stdin.Artifact: map[string]any{"bytes": evidence[i].Bytes, "digest": evidence[i].Digest}}
		}
		if action.Bind != "" && len(inherit) > 0 {
			request["inheritEnv"] = inherit
		}
		label := fmt.Sprintf("%s-%d", phase, index)
		release.Steps = append(release.Steps, releaseStep{Label: label, Attempt: label, Request: request})
	}
	// the steps' string outputs, such as the count of what the restore wrote (spec.restoredCount)
	return r.runRestoreGroup(ctx, restore, c, catalog, release, status, func(_ int, step StepStatus) (string, error) {
		for k, v := range step.Outputs {
			if status.Checked == nil {
				status.Checked = map[string]string{}
			}
			status.Checked[k] = v
		}
		return "", nil
	})
}

// stopRestore honours a person's stop of a running procedure Restore: it removes the Jobs its steps run in, ends the
// running steps as stopped and records the Restore as Stopped by the person before it removes the target and the run
// volume as a failed restore's are. A pass after a removal that failed only removes again.
func (r *Runner) stopRestore(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus, stop api.RunStop) error {
	ns := restore.GetNamespace()
	background := metav1.DeletePropagationBackground
	// the running steps' logs are kept before their Jobs go, and their Pods with them
	r.keepEndingRestoreLogs(ctx, restore, status.Steps)
	for _, job := range stepJobs(string(restore.GetUID()), status.Steps) {
		if err := ignoreGone(r.Kube.BatchV1().Jobs(ns).Delete(ctx, job, metav1.DeleteOptions{PropagationPolicy: &background})); err != nil {
			return err
		}
	}
	for _, s := range status.Steps {
		if s.State == api.Running {
			setStep(&status, s.Name, api.RunStopped, "stopped by "+stop.RequestedBy, r.Now())
		}
	}
	cause := failure.Classed(failure.Stopped, errors.New(stop.Said()))
	r.Log.Info("restore stopped; removing its target", "namespace", ns, "restore", restore.GetName(), "by", stop.RequestedBy)
	return r.finishRestore(ctx, restore, status, cause)
}

// stepJobs are the Jobs a procedure Restore's steps may run in: the fetch, and each prepare, restore and verify step
// it recorded and the one after, whose Job a pass may have released before it recorded the step. The target's services
// are Pods, which the removal of the target takes.
func stepJobs(uid string, steps []api.Step) []string {
	jobs := []string{shortName(uid, "fetch")}
	next := map[string]int{"prepare": 1, "restore": 1, "verify": 1, "into": 1, "recover": 1}
	for _, s := range steps {
		kind, n, numbered := strings.Cut(s.Name, "-")
		if _, known := next[kind]; known && numbered {
			if i, err := strconv.Atoi(n); err == nil && i >= next[kind] {
				next[kind] = i + 1
			}
		}
	}
	for _, kind := range []string{"prepare", "restore", "verify", "into", "recover"} {
		for i := 1; i <= next[kind]; i++ {
			jobs = append(jobs, shortName(uid, fmt.Sprintf("%s%d", jobLetter[kind], i)))
		}
	}
	return jobs
}

// jobLetter is the letter of a phase's step Jobs (shortName): a recover's are c, since r is a restore step's.
var jobLetter = map[string]string{"prepare": "p", "restore": "r", "verify": "v", "into": "i", "recover": "c"}

// removeTarget removes a Restore's private target: its services' Pods, Services and claims, and its credentials and
// prepared key material, which go by label without being read: the coordinator never lists a namespace's Secrets.
func (r *Runner) removeTarget(ctx context.Context, restore *unstructured.Unstructured) error {
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	selector := metav1.ListOptions{LabelSelector: api.Key("run") + "=" + uid + "," + api.Key("target")}
	var errs []error
	pods, err := r.Kube.CoreV1().Pods(ns).List(ctx, selector)
	errs = append(errs, err)
	if err == nil {
		for _, p := range pods.Items {
			errs = append(errs, ignoreGone(r.Kube.CoreV1().Pods(ns).Delete(ctx, p.Name, metav1.DeleteOptions{})))
			errs = append(errs, ignoreGone(r.Kube.CoreV1().Services(ns).Delete(ctx, p.Name, metav1.DeleteOptions{})))
			errs = append(errs, ignoreGone(r.Kube.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, p.Name, metav1.DeleteOptions{})))
		}
	}
	errs = append(errs, r.Kube.CoreV1().Secrets(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, selector))
	return errors.Join(errs...)
}

// finishRestore removes the private target and the run volume, writes the restore's record into the journal and then
// the Restore's outcome.
func (r *Runner) finishRestore(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus, cause error) error {
	ns, uid := restore.GetNamespace(), string(restore.GetUID())
	if cause != nil && status.cause() != cause.Error() {
		// the cause is recorded before the target is removed, so a removal that fails cannot hide it
		status.outcome(metav1.ConditionFalse, string(classOf(cause, failure.PlatformError)), cause.Error(), restore.GetGeneration(), r.Now())
		if err := r.writeRestore(ctx, restore, status); err != nil {
			return err
		}
		r.Log.Warn("restore failed; removing its target", "namespace", ns, "restore", restore.GetName(), "reason", cause)
	}
	r.keepEndingRestoreLogs(ctx, restore, status.Steps)
	// the run's prepare identity, and the granted copies of prepare, into and recover steps' credentials, go too
	errs := []error{r.removeTarget(ctx, restore)}
	errs = append(errs, ignoreGone(r.Kube.CoreV1().Secrets(r.Journal).Delete(ctx, prepareIdentityName(uid), metav1.DeleteOptions{})))
	if requestOf(restore).Mode == api.ModeRecover {
		// the recover hold ends with the recover, before the Restore says it ended
		errs = append(errs, ignoreGone(r.Kube.CoreV1().ConfigMaps(r.Journal).Delete(ctx, recoverHoldName(uid), metav1.DeleteOptions{})))
	}
	for _, s := range status.Steps {
		for kind, short := range map[string]string{"prepare-": "p", "into-": "i", "recover-": jobLetter["recover"]} {
			if n, ok := strings.CutPrefix(s.Name, kind); ok {
				if i, err := strconv.Atoi(n); err == nil {
					errs = append(errs, r.releaseGranted(ctx, ns, shortName(uid, fmt.Sprintf("%s%d", short, i))))
				}
			}
		}
	}
	errs = append(errs, r.releaseRun(ctx, restore))
	if err := errors.Join(errs...); err != nil {
		// the target must go before the Restore reports an outcome; the next pass retries the removal
		return err
	}
	switch {
	case failure.ClassOf(cause) == failure.Stopped:
		status.Phase = api.RunStopped
	case cause != nil:
		status.Phase = api.Failed
		stopRunningSteps(&status, cause, r.Now())
	case requestOf(restore).Mode == api.ModeInto:
		status.Phase = api.Succeeded
		req := requestOf(restore)
		t := req.Authorization.Target
		message := fmt.Sprintf("restored the final point %s into %s %s and checked it there", status.FinalPoint, t.Kind, t.Name) + checkedSuffix(status)
		if req.Import.Name != "" {
			message = fmt.Sprintf("restored point %s of %s through import %s into %s %s and checked it there", req.Import.Point, req.Import.DataSet, req.Import.Name, t.Kind, t.Name) + checkedSuffix(status)
		}
		status.outcome(metav1.ConditionTrue, "Restored", message, restore.GetGeneration(), r.Now())
	case requestOf(restore).Mode == api.ModeRecover:
		status.Phase = api.Succeeded
		req := requestOf(restore)
		s := req.Authorization.Store
		message := fmt.Sprintf("restored point %s into %s %s, overwriting what it held, and checked it there", req.RecoveryPointRef.ID, s.Kind, s.Name)
		if status.FinalPoint != "" {
			message += "; the final point " + status.FinalPoint + " holds what it held before"
		} else {
			message += "; no final point was taken of what it held before"
		}
		reason := "Recovered"
		if status.Nothing != "" {
			reason, message = api.RestoredNothing, status.Nothing+"; "+message
		}
		status.outcome(metav1.ConditionTrue, reason, message+checkedSuffix(status), restore.GetGeneration(), r.Now())
	case requestOf(restore).Mode == api.ModeBeside && status.Target != nil:
		status.Phase = api.Succeeded
		t := status.Target
		message := fmt.Sprintf("restored point %s into the new %s %s beside the live data and checked it there; it stays until a person removes it",
			requestOf(restore).RecoveryPointRef.ID, t.Kind, t.Name) + checkedSuffix(status)
		status.outcome(metav1.ConditionTrue, "Restored", message, restore.GetGeneration(), r.Now())
	case status.Nothing != "":
		status.Phase = api.Succeeded
		status.outcome(metav1.ConditionTrue, api.RestoredNothing, status.Nothing+" in a private target, which was removed", restore.GetGeneration(), r.Now())
	default:
		status.Phase = api.Succeeded
		status.outcome(metav1.ConditionTrue, "Verified", "restored and verified in a private target, which was removed", restore.GetGeneration(), r.Now())
	}
	// the record first: a Restore that says it ended has its record in the journal
	if err := r.recordRestore(ctx, restore, requestOf(restore), status); err != nil {
		return err
	}
	return r.writeRestore(ctx, restore, status)
}

// stopRunningSteps ends the steps a failed restore left running, once its target is gone. The running step failed with
// the restore's cause unless another step already failed; then it was stopped with it.
func stopRunningSteps(status *restoreStatus, cause error, now time.Time) {
	stopped := slices.ContainsFunc(status.Steps, func(s api.Step) bool { return s.State == api.Failed })
	for _, s := range status.Steps {
		switch {
		case s.State != api.Running:
		case stopped:
			// the failing step and the Restore's condition carry the class
			setStep(status, s.Name, api.Failed, "stopped: the restore failed", now)
		default:
			_ = failStep(status, s.Name, classOf(cause, failure.PlatformError), cause, now)
		}
	}
}

// writeRestore stores the Restore's status and reports what changed in it as Events.
// stepMessages say what a running restore does during its steps that are not the procedure's own.
var stepMessages = map[string]string{"fetch": "fetching the point", "target": "starting the private target"}

// followStep has a running restore's message say the step it is on: the first one still running, since a Pod of several
// steps runs them in order and each ends as its container ends. Without a running step the message stays.
func (s *restoreStatus) followStep() {
	c := meta.FindStatusCondition(s.Conditions, Succeeded)
	i := slices.IndexFunc(s.Steps, func(st api.Step) bool { return st.State == api.Running })
	if c == nil || c.Status != metav1.ConditionUnknown || i < 0 {
		return
	}
	step := s.Steps[i]
	switch {
	case stepMessages[step.Name] != "":
		c.Message = stepMessages[step.Name]
	case step.Message != "":
		c.Message = step.Message
	default:
		c.Message = "running " + step.Name
	}
}

func (r *Runner) writeRestore(ctx context.Context, restore *unstructured.Unstructured, status restoreStatus) error {
	status.Conditions = slices.Clone(status.Conditions)
	status.followStep()
	var spec restoreSpec
	var before restoreStatus
	if err := errors.Join(api.Decode(restore.Object, &spec, "spec"), api.Decode(restore.Object, &before, "status")); err != nil {
		return err
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if old, ok := restore.Object["status"].(map[string]any); ok {
		for k, v := range old {
			if _, mine := m[k]; !mine && k != "steps" && k != "phase" && k != "conditions" && k != "backup" && k != "run" && k != "pointDataSetUID" {
				m[k] = v
			}
		}
	}
	obj := restore.DeepCopy()
	obj.Object["status"] = m
	updated, err := r.Platform.Resource(Restores).Namespace(obj.GetNamespace()).UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	restore.Object = updated.Object
	r.restoreEvents(ctx, restore, spec, before, status)
	return nil
}

// serviceVolume is the size of a service's request-scoped volume: its declared storage, else the run volume's.
func (r *Runner) serviceVolume(svc ServiceSpec) (resource.Quantity, error) {
	if svc.Storage == "" {
		return r.RunVolume, nil
	}
	q, err := resource.ParseQuantity(svc.Storage)
	if err != nil || q.Sign() <= 0 {
		return resource.Quantity{}, fmt.Errorf("the recovery service's storage %q is no positive quantity", svc.Storage)
	}
	return q, nil
}

// requestOf reads a Restore's request; one that cannot be read is none.
func requestOf(restore *unstructured.Unstructured) restoreSpec {
	var s restoreSpec
	_ = api.Decode(restore.Object, &s, "spec")
	return s
}

// PointOutputScalars are the scalars of a point's recorded capture outputs, $(point.outputs.<name>), which a restore,
// verify or into step of the point reads.
func PointOutputScalars(outputs map[string]string) map[string]string {
	scalars := make(map[string]string, len(outputs))
	for name, value := range outputs {
		scalars["point.outputs."+name] = value
	}
	return scalars
}
