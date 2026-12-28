package online

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

// The procedure resources a recover's plan reads its declaration from.
var (
	clusterProcedures    = api.DataSets.GroupVersion().WithResource("clusterbackupprocedures")
	namespacedProcedures = api.DataSets.GroupVersion().WithResource("backupprocedures")
)

// RecoverPlan is what a recover of a data set's point does to its subject, as the person reads it before they confirm:
// what it overwrites and loses in the procedure's words with the point's time, whether a final point is taken first,
// and the workloads the procedure names as stopped that still run.
type RecoverPlan struct {
	DataSet    string // <namespace>/<data set>
	Point      string // the chosen point
	Run        string // the run that took the point, which says when
	Overwrites string // the procedure's spec.recover.description with the point's time
	FinalPoint bool   // whether the coordinator takes a final point of the subject first
	// Stopped are the workloads the procedure names as stopped while it writes, and Running those of them that run
	// now, which the command stops after the confirmation and starts again once the recover passed.
	Stopped []enrollment.Workload
	Running []StoppedWorkload
}

// ErrNotConfirmed says that a recover was not confirmed: the person names the data set with --confirm once they read its
// plan.
var ErrNotConfirmed = errors.New("not confirmed")

// PlanRecover reads what a recover of the point would overwrite: the DataSet's procedure as it is now, which must
// declare recover, the point's run from the archive API, and the stopped workloads' replicas.
func PlanRecover(ctx context.Context, core kubernetes.Interface, dyn dynamic.Interface, namespace, dataSet, point string, finalPoint bool) (RecoverPlan, error) {
	plan := RecoverPlan{DataSet: namespace + "/" + dataSet, Point: point, FinalPoint: finalPoint}
	recovers, err := procedureRecover(ctx, dyn, namespace, dataSet)
	if err != nil {
		return plan, err
	}
	run, err := pointRun(ctx, dyn, namespace, dataSet, point)
	if err != nil {
		return plan, err
	}
	plan.Run = run
	plan.Overwrites = recovers.Overwrites(run)
	plan.Stopped = recovers.Stopped
	for _, w := range recovers.Stopped {
		want, _, err := workloadReplicas(ctx, core, namespace, w)
		if err != nil {
			return plan, err
		}
		if want > 0 {
			plan.Running = append(plan.Running, StoppedWorkload{Kind: w.Kind, Name: w.Name, Replicas: want})
		}
	}
	return plan, nil
}

// procedureRecover is how the data set's procedure, as it is now, recovers its store; refused when it declares none.
func procedureRecover(ctx context.Context, dyn dynamic.Interface, namespace, dataSet string) (*enrollment.RecoverSpec, error) {
	ds, err := dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("the DataSet %s/%s: %w", namespace, dataSet, err)
	}
	var spec struct {
		ProcedureRef struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"procedureRef"`
	}
	if err := api.Decode(ds.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	var procs dynamic.ResourceInterface = dyn.Resource(clusterProcedures)
	if spec.ProcedureRef.Kind == "BackupProcedure" {
		procs = dyn.Resource(namespacedProcedures).Namespace(namespace)
	}
	proc, err := procs.Get(ctx, spec.ProcedureRef.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("the procedure %s %s: %w", spec.ProcedureRef.Kind, spec.ProcedureRef.Name, err)
	}
	recovers, err := enrollment.Recover(proc)
	if err == nil && recovers == nil {
		err = enrollment.RecoverRefusedError{Procedure: enrollment.Procedure{Kind: proc.GetKind(), Name: proc.GetName()}}
	}
	return recovers, err
}

// StoppedByProcedure are the workloads the data set's procedure names as stopped while a recover writes.
func StoppedByProcedure(ctx context.Context, dyn dynamic.Interface, namespace, dataSet string) ([]enrollment.Workload, error) {
	recovers, err := procedureRecover(ctx, dyn, namespace, dataSet)
	if err != nil {
		return nil, err
	}
	return recovers.Stopped, nil
}

// RecoverRun is a Restore in mode recover of a data set.
type RecoverRun struct {
	Name, UID, Point string
	Created          metav1.Time
	// Unfinished says that it has no outcome yet.
	Unfinished bool
	RestoreEnd
}

// Recovers are the data set's Restores in mode recover, the newest first.
func Recovers(ctx context.Context, dyn dynamic.Interface, namespace, dataSet string) ([]RecoverRun, error) {
	list, err := dyn.Resource(pointRestores).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list restores: %w", err)
	}
	var runs []RecoverRun
	for _, item := range list.Items {
		var spec v1alpha2.RestoreSpec
		if err := api.Decode(item.Object, &spec, "spec"); err != nil {
			return nil, err
		}
		if spec.Mode != api.ModeRecover || spec.DataSetRef.Name != dataSet {
			continue
		}
		end, err := restoreEnd(item.Object, item.GetAnnotations())
		if err != nil {
			return nil, err
		}
		run := RecoverRun{Name: item.GetName(), UID: string(item.GetUID()), Created: item.GetCreationTimestamp(), RestoreEnd: end,
			Unfinished: !api.RestoreFinished(end.Phase)}
		if spec.RecoveryPointRef != nil {
			run.Point = spec.RecoveryPointRef.ID
		}
		runs = append(runs, run)
	}
	slices.SortStableFunc(runs, func(a, b RecoverRun) int {
		return cmp.Or(b.Created.Compare(a.Created.Time), cmp.Compare(b.Name, a.Name))
	})
	return runs, nil
}

// workloadReplicas are a Deployment's or StatefulSet's wanted and running replicas; an absent one runs none.
func workloadReplicas(ctx context.Context, core kubernetes.Interface, namespace string, w enrollment.Workload) (want, have int32, err error) {
	switch w.Kind {
	case "Deployment":
		d, err := core.AppsV1().Deployments(namespace).Get(ctx, w.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return 0, 0, nil
		}
		if err != nil {
			return 0, 0, err
		}
		return replicas(d.Spec.Replicas), d.Status.Replicas, nil
	case "StatefulSet":
		s, err := core.AppsV1().StatefulSets(namespace).Get(ctx, w.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return 0, 0, nil
		}
		if err != nil {
			return 0, 0, err
		}
		return replicas(s.Spec.Replicas), s.Status.Replicas, nil
	}
	return 0, 0, fmt.Errorf("%s is no Deployment or StatefulSet", w)
}

func replicas(p *int32) int32 {
	if p == nil {
		return 1
	}
	return *p
}

// StoppedWorkload is a workload a recover's command stops before the recover writes, with the replicas it starts it
// with again once the recover passed; the Restore keeps the list (api.StoppedWorkloads), so a command run again with
// the same request name starts them.
type StoppedWorkload struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Replicas int32  `json:"replicas"`
}

func (w StoppedWorkload) String() string {
	return fmt.Sprintf("%s %s (%d replicas)", w.Kind, w.Name, w.Replicas)
}

// StopPoll is how often StopWorkloads and WaitRestore look again; tests shorten it.
var StopPoll = 5 * time.Second

// StopWorkloads scales each workload to 0 with the caller's identity and waits until each runs no Pod, at most
// timeout.
func StopWorkloads(ctx context.Context, core kubernetes.Interface, namespace string, workloads []StoppedWorkload, timeout time.Duration) error {
	return stopWorkloads(ctx, core, namespace, workloads, timeout, "")
}

// stopWorkloads is StopWorkloads, which records on each workload the Restore it is stopped for, when one is named.
func stopWorkloads(ctx context.Context, core kubernetes.Interface, namespace string, workloads []StoppedWorkload, timeout time.Duration, restore string) error {
	for _, w := range workloads {
		var record any
		if restore != "" {
			raw, err := json.Marshal(StopRecord{Restore: restore, Replicas: w.Replicas})
			if err != nil {
				return err
			}
			record = string(raw)
		}
		if err := scale(ctx, core, namespace, w, 0, record); err != nil {
			return fmt.Errorf("stop %s: %w", w, err)
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		var running []string
		for _, w := range workloads {
			_, have, err := workloadReplicas(ctx, core, namespace, enrollment.Workload{Kind: w.Kind, Name: w.Name})
			if err != nil {
				return err
			}
			if have > 0 {
				running = append(running, fmt.Sprintf("%s %s", w.Kind, w.Name))
			}
		}
		if len(running) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("these still run Pods after %s: %s", timeout, strings.Join(running, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(StopPoll):
		}
	}
}

// StopRecord is what a console keeps on a workload it stopped for a recover (api.StoppedForRecover).
type StopRecord struct {
	Restore  string `json:"restore"`
	Replicas int32  `json:"replicas"`
}

// WorkloadState is a workload a recover stops: the replicas it asks for now and what a console recorded on it, nil when
// none did.
type WorkloadState struct {
	Kind, Name string
	Replicas   int32
	Record     *StopRecord
}

// ReadWorkloads reads the state of the workloads a procedure names as stopped; an absent one is left out.
func ReadWorkloads(ctx context.Context, core kubernetes.Interface, namespace string, workloads []enrollment.Workload) ([]WorkloadState, error) {
	var states []WorkloadState
	for _, w := range workloads {
		var annotations map[string]string
		var want int32
		switch w.Kind {
		case "Deployment":
			d, err := core.AppsV1().Deployments(namespace).Get(ctx, w.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			annotations, want = d.Annotations, replicas(d.Spec.Replicas)
		case "StatefulSet":
			s, err := core.AppsV1().StatefulSets(namespace).Get(ctx, w.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			annotations, want = s.Annotations, replicas(s.Spec.Replicas)
		default:
			return nil, fmt.Errorf("%s is no Deployment or StatefulSet", w)
		}
		state := WorkloadState{Kind: w.Kind, Name: w.Name, Replicas: want}
		var record StopRecord
		if raw := annotations[api.Key(api.StoppedForRecover)]; raw != "" && json.Unmarshal([]byte(raw), &record) == nil && record.Replicas > 0 {
			state.Record = &record
		}
		states = append(states, state)
	}
	return states, nil
}

// StartWorkloads scales each workload back to the replicas it ran with, with the caller's identity.
func StartWorkloads(ctx context.Context, core kubernetes.Interface, namespace string, workloads []StoppedWorkload) error {
	var errs []error
	for _, w := range workloads {
		if err := scale(ctx, core, namespace, w, w.Replicas, nil); err != nil {
			errs = append(errs, fmt.Errorf("start %s: %w", w, err))
		}
	}
	return errors.Join(errs...)
}

// scale sets a workload's replicas and, in the same patch, the record of why it is stopped: record is its text, or nil to
// remove one.
func scale(ctx context.Context, core kubernetes.Interface, namespace string, w StoppedWorkload, to int32, record any) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{api.Key(api.StoppedForRecover): record}},
		"spec":     map[string]any{"replicas": to},
	})
	if err != nil {
		return err
	}
	options := metav1.PatchOptions{FieldManager: FieldManager}
	switch w.Kind {
	case "Deployment":
		_, err = core.AppsV1().Deployments(namespace).Patch(ctx, w.Name, types.MergePatchType, patch, options)
	case "StatefulSet":
		_, err = core.AppsV1().StatefulSets(namespace).Patch(ctx, w.Name, types.MergePatchType, patch, options)
	default:
		err = fmt.Errorf("%s is no Deployment or StatefulSet", w.Kind)
	}
	return err
}

// RestoreEnd is how a Restore ended: its phase, its outcome's message, the final point it took and the workloads its
// command stopped.
type RestoreEnd struct {
	Phase, Message, FinalPoint string
	Stopped                    []StoppedWorkload
}

// WaitRestore waits for the requested recovery and reports each new outcome message. A name collision must
// be detected before consuming the outcome or the list of writers to restart.
func (r PointRequest) WaitRestore(ctx context.Context, dyn dynamic.Interface, progress func(string)) (RestoreEnd, error) {
	last := ""
	for {
		obj, err := dyn.Resource(pointRestores).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
		if err != nil {
			return RestoreEnd{}, err
		}
		var spec v1alpha2.RestoreSpec
		if err := api.Decode(obj.Object, &spec, "spec"); err != nil {
			return RestoreEnd{}, err
		}
		if spec.Mode != r.Mode || spec.DataSetRef.Name != r.DataSet || spec.RecoveryPointRef == nil || spec.RecoveryPointRef.ID != r.Point ||
			(spec.FinalPoint == api.FinalPointSkip) != r.SkipFinalPoint {
			return RestoreEnd{}, fmt.Errorf("the Restore %s/%s already names a different recovery request; check the data set, mode, point and final-point setting, or choose another request name", r.Namespace, r.Name)
		}
		end, err := restoreEnd(obj.Object, obj.GetAnnotations())
		if err != nil {
			return end, err
		}
		if end.Message != "" && end.Message != last {
			progress(end.Message)
			last = end.Message
		}
		if api.RestoreFinished(end.Phase) {
			return end, nil
		}
		select {
		case <-ctx.Done():
			return end, ctx.Err()
		case <-time.After(StopPoll):
		}
	}
}

func restoreEnd(object map[string]any, annotations map[string]string) (RestoreEnd, error) {
	var status struct {
		Phase      string `json:"phase"`
		FinalPoint string `json:"finalPoint"`
		Conditions []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"conditions"`
	}
	if err := api.Decode(object, &status, "status"); err != nil {
		return RestoreEnd{}, err
	}
	end := RestoreEnd{Phase: status.Phase, FinalPoint: status.FinalPoint}
	for _, c := range status.Conditions {
		if c.Type == "Succeeded" {
			end.Message = c.Message
		}
	}
	if raw := annotations[api.Key(api.StoppedWorkloads)]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &end.Stopped); err != nil {
			return end, fmt.Errorf("the Restore's %s: %w", api.Key(api.StoppedWorkloads), err)
		}
	}
	return end, nil
}

// pointRun is the run of a data set's point, from the archive API's RecoveryPoints of the namespace.
func pointRun(ctx context.Context, dyn dynamic.Interface, namespace, dataSet, point string) (string, error) {
	list, err := dyn.Resource(archive.RecoveryPoints).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("read the point's time from the archive API: %w", err)
	}
	for _, p := range list.Items {
		var rp struct {
			DataSet struct {
				Name string `json:"name"`
			} `json:"dataSet"`
			ID  string `json:"id"`
			Run string `json:"run"`
		}
		if api.Decode(p.Object, &rp, "spec") == nil && rp.DataSet.Name == dataSet && rp.ID == point && rp.Run != "" {
			return rp.Run, nil
		}
	}
	return "", fmt.Errorf("%s/%s has no recovery point %s", namespace, dataSet, point)
}

// RecoverRequest is how Request stops the writers and requests a recover's Restore.
type RecoverRequest struct {
	Core    kubernetes.Interface
	Dyn     dynamic.Interface
	Running []StoppedWorkload // the workloads to stop, with the replicas they ran with
	Timeout time.Duration     // for their Pods to end
	// Console records on each workload why it is stopped, and refuses a Restore name another request took instead of
	// taking that Restore for its own.
	Console bool
	// Stopped runs once the workloads run no Pod; CreateFailed with the error of a create that stored the Restore.
	Stopped      func()
	CreateFailed func(error)
}

// StopError says that the workloads could not be stopped; some of them may be.
type StopError struct{ Err error }

func (e StopError) Error() string { return e.Err.Error() }
func (e StopError) Unwrap() error { return e.Err }

// RejectedError says that the API server refused the Restore before it stored it, and the workloads were started again,
// unless Start says why not.
type RejectedError struct{ Err, Start error }

func (e RejectedError) Error() string { return e.Err.Error() }
func (e RejectedError) Unwrap() error { return e.Err }

// UnknownError says that nobody knows whether the Restore exists: the workloads stay stopped.
type UnknownError struct{ Err, Check error }

func (e UnknownError) Error() string { return e.Err.Error() }
func (e UnknownError) Unwrap() error { return e.Err }

// ErrNameTaken says that another request made the Restore of this name meanwhile; the workloads stay stopped for it.
var ErrNameTaken = errors.New("another recover of this data set was requested meanwhile")

// Request stops the workloads, as the caller, and requests the recover's Restore, which keeps them.
func (r *PointRequest) Request(ctx context.Context, q RecoverRequest) error {
	if len(q.Running) > 0 {
		record := ""
		if q.Console {
			record = r.Name
		}
		if err := stopWorkloads(ctx, q.Core, r.Namespace, q.Running, q.Timeout, record); err != nil {
			return StopError{err}
		}
		if q.Stopped != nil {
			q.Stopped()
		}
	}
	r.Stopped = q.Running
	_, createErr := r.Create(ctx, q.Dyn)
	switch {
	case createErr == nil:
		return nil
	case q.Console && apierrors.IsAlreadyExists(createErr), q.Console && r.takenByAnother(ctx, q.Dyn):
		return ErrNameTaken
	case apierrors.IsInvalid(createErr) || apierrors.IsForbidden(createErr) || apierrors.IsUnauthorized(createErr) || apierrors.IsBadRequest(createErr) ||
		// a console pins the admission's binding, and refuses the create whose source changed
		(q.Console && apierrors.IsConflict(createErr)):
		// The API rejected the request before it was stored.
		return RejectedError{createErr, StartWorkloads(ctx, q.Core, r.Namespace, q.Running)}
	}
	// A lost response can leave the coordinator writing into the subject.
	if _, err := q.Dyn.Resource(pointRestores).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{}); err != nil {
		return UnknownError{createErr, err}
	}
	if q.CreateFailed != nil {
		q.CreateFailed(createErr)
	}
	return nil
}

// takenByAnother says that a Restore of this name exists that asks for something else: another request made it.
func (r *PointRequest) takenByAnother(ctx context.Context, dyn dynamic.Interface) bool {
	stored, err := dyn.Resource(pointRestores).Namespace(r.Namespace).Get(ctx, r.Name, metav1.GetOptions{})
	if err != nil {
		return false
	}
	point, _, _ := unstructured.NestedString(stored.Object, "spec", "recoveryPointRef", "id")
	reason, _, _ := unstructured.NestedString(stored.Object, "spec", "reason")
	return point != r.Point || reason != r.Reason
}

// Text is the plan as the person reads it before they confirm.
func (p RecoverPlan) Text() string { return p.TextFor("this command") }

// TextFor is the plan when actor is what does it.
func (p RecoverPlan) TextFor(actor string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "A recover of %s overwrites its store with point %s:\n  %s\n", p.DataSet, p.Point, p.Overwrites)
	if p.FinalPoint {
		b.WriteString("The platform takes a final point of what the store holds now before it overwrites it, so the recover can be undone.\n")
	} else {
		b.WriteString("No final point is taken (--skip-final-point): what the store holds now is not kept.\n")
	}
	b.WriteString("The point is restored and verified in a private target first; only when that passed is the store overwritten.\n")
	if len(p.Running) > 0 {
		names := make([]string, len(p.Running))
		for i, w := range p.Running {
			names[i] = w.String()
		}
		fmt.Fprintf(&b, "Once you confirm, %s stops %s, as you, before the recover writes; it starts them again only when the recover passed. If it fails they stay stopped.\n", actor, strings.Join(names, ", "))
	}
	return b.String()
}

// ScaleCommands are the kubectl commands, each begun with kubectl (the program with its cluster and namespace), that start
// stopped workloads with the replicas they ran with.
func ScaleCommands(kubectl string, workloads []StoppedWorkload) []string {
	commands := make([]string, len(workloads))
	for i, w := range workloads {
		commands[i] = fmt.Sprintf("%s scale %s/%s --replicas=%d", kubectl, strings.ToLower(w.Kind), w.Name, w.Replicas)
	}
	return commands
}
