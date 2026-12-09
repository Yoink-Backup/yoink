package coordinator

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// maxEventMessage is the longest Event message the coordinator writes, in bytes.
const maxEventMessage = 1024

// The verbs of a step's states in its Events' reasons: a released capture step has started.
var stepVerbs = map[string]string{StepReleased: "Started", api.Running: "Started", StepSucceeded: "Succeeded", StepFailed: "Failed", StepStopped: "Stopped"}

// event records one Event on obj: a Warning for a failure, else Normal.
func (r *Runner) event(obj *core.ObjectReference, warning bool, reason, format string, args ...any) {
	if r.Events == nil {
		return
	}
	kind := core.EventTypeNormal
	if warning {
		kind = core.EventTypeWarning
	}
	r.Events.Event(obj, kind, reason, fit(fmt.Sprintf(format, args...), maxEventMessage))
}

func reference(obj *unstructured.Unstructured) *core.ObjectReference {
	return &core.ObjectReference{APIVersion: obj.GetAPIVersion(), Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: obj.GetUID()}
}

// dataSetReference is the DataSet a run belongs to. Its UID, which kubectl describe and the console match Events by,
// is the Restore's authorization's or, for a Backup, the live DataSet's; a DataSet that cannot be read gets none.
func (r *Runner) dataSetReference(ctx context.Context, namespace, name string, uid types.UID) *core.ObjectReference {
	if uid == "" {
		if live, err := r.Platform.Resource(api.DataSets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			uid = live.GetUID()
		}
	}
	return &core.ObjectReference{APIVersion: api.DataSets.GroupVersion().String(), Kind: "DataSet", Namespace: namespace, Name: name, UID: uid}
}

// classed is a failure's class before its message, as an Event shows it.
func classed(reason, message string) string {
	if reason == "" {
		return message
	}
	return reason + ": " + message
}

// backupEvents reports what changed from the stored status before to the one now written: each step's start and end on
// the Backup, and the run's start and outcome on the Backup and its DataSet.
func (r *Runner) backupEvents(ctx context.Context, backup *unstructured.Unstructured, dataSet string, before, now RunStatus) {
	if r.Events == nil {
		return
	}
	run := reference(backup)
	if before.Phase == "" && now.Phase == PhaseRunning {
		ds := r.dataSetReference(ctx, backup.GetNamespace(), dataSet, "")
		r.event(run, false, "BackupStarted", "backup %s of %s started", backup.GetName(), dataSet)
		r.event(ds, false, "BackupStarted", "backup %s started", backup.GetName())
	}
	for _, s := range now.Steps {
		i := slices.IndexFunc(before.Steps, func(b StepStatus) bool { return b.Phase == s.Phase && b.Index == s.Index && b.Attempt == s.Attempt })
		verb, ok := stepVerbs[s.State]
		if !ok || (i >= 0 && before.Steps[i].State == s.State) {
			continue
		}
		what := fmt.Sprintf("%s step %d (Job %s)", s.Phase, s.Index, s.Job)
		if s.State == StepFailed {
			r.event(run, true, api.ReasonOf(s.Phase)+verb, "%s failed: %s", what, classed(s.Reason, s.Message))
			continue
		}
		r.event(run, false, api.ReasonOf(s.Phase)+verb, "%s %s", what, strings.ToLower(verb))
	}
	if waitsForSubject(now) && !waitsForSubject(before) {
		ds := r.dataSetReference(ctx, backup.GetNamespace(), dataSet, "")
		r.event(run, false, "BackupWaitsForSubject", "backup %s: %s", backup.GetName(), now.Message)
		r.event(ds, false, "BackupWaitsForSubject", "backup %s: %s", backup.GetName(), now.Message)
	}
	if before.Phase == now.Phase || !terminal(now.Phase) {
		return
	}
	ds := r.dataSetReference(ctx, backup.GetNamespace(), dataSet, "")
	if now.Phase == PhaseSubjectNotReady {
		r.event(run, true, "BackupSubjectNotReady", "backup %s: %s", backup.GetName(), now.Message)
		r.event(ds, true, "BackupSubjectNotReady", "backup %s: %s", backup.GetName(), now.Message)
		return
	}
	if now.Phase == PhaseStopped {
		r.event(run, false, "BackupStopped", "backup %s: %s", backup.GetName(), now.Message)
		r.event(ds, false, "BackupStopped", "backup %s: %s", backup.GetName(), now.Message)
		return
	}
	if now.Phase == PhaseFailed {
		r.event(run, true, "BackupFailed", "backup %s failed: %s", backup.GetName(), classed(now.Reason, now.Message))
		r.event(ds, true, "BackupFailed", "backup %s failed: %s", backup.GetName(), classed(now.Reason, now.Message))
		return
	}
	var sealed string
	if now.Point != nil {
		sealed = fmt.Sprintf(": point %s in run %s, %d bytes", now.Point.ID, now.Point.Run, now.Point.Bytes)
	}
	r.event(run, false, "BackupSucceeded", "backup %s succeeded%s", backup.GetName(), sealed)
	r.event(ds, false, "BackupSucceeded", "backup %s succeeded%s", backup.GetName(), sealed)
}

// restoreEvents reports what changed from the stored status before to the one now written: each step's start and end
// on the Restore, and its start and outcome on the Restore and its DataSet, as a restore test's for mode `drill`.
func (r *Runner) restoreEvents(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, before, now restoreStatus) {
	if r.Events == nil {
		return
	}
	run := reference(restore)
	ds := r.dataSetReference(ctx, restore.GetNamespace(), spec.DataSetRef.Name, types.UID(spec.Authorization.DataSetUID))
	kind, passed := "Restore", "Succeeded"
	if spec.Mode == api.ModeDrill {
		kind, passed = "RestoreTest", "Passed"
	}
	if before.Phase == "" && now.Phase == api.Running {
		r.event(run, false, kind+"Started", "%s of %s from point %s started", restore.GetName(), spec.DataSetRef.Name, spec.RecoveryPointRef.ID)
		r.event(ds, false, kind+"Started", "%s from point %s started", restore.GetName(), spec.RecoveryPointRef.ID)
	}
	for _, s := range now.Steps {
		i := slices.IndexFunc(before.Steps, func(b api.Step) bool { return b.Name == s.Name })
		verb, ok := stepVerbs[s.State]
		if !ok || (i >= 0 && before.Steps[i].State == s.State) {
			continue
		}
		step := stepKind(s.Name)
		if s.State == api.Failed {
			r.event(run, true, api.ReasonOf(step)+verb, "%s failed: %s", s.Name, classed(s.Reason, s.Message))
			continue
		}
		message := strings.ToLower(verb)
		if s.Message != "" {
			message += ": " + s.Message
		}
		r.event(run, false, api.ReasonOf(step)+verb, "%s %s", s.Name, message)
	}
	if before.Phase == now.Phase || !api.RestoreFinished(now.Phase) {
		return
	}
	if now.Phase == api.RunStopped {
		var said string
		if c := meta.FindStatusCondition(now.Conditions, Succeeded); c != nil {
			said = c.Message
		}
		r.event(run, false, kind+"Stopped", "%s: %s", restore.GetName(), said)
		r.event(ds, false, kind+"Stopped", "%s: %s", restore.GetName(), said)
		return
	}
	if now.Phase == api.Failed {
		var c metav1.Condition
		if found := meta.FindStatusCondition(now.Conditions, Succeeded); found != nil {
			c = *found
		}
		r.event(run, true, kind+"Failed", "%s failed: %s", restore.GetName(), classed(c.Reason, c.Message))
		r.event(ds, true, kind+"Failed", "%s failed: %s", restore.GetName(), classed(c.Reason, c.Message))
		return
	}
	r.event(run, false, kind+passed, "%s of point %s %s", restore.GetName(), spec.RecoveryPointRef.ID, strings.ToLower(passed))
	r.event(ds, false, kind+passed, "%s of point %s %s", restore.GetName(), spec.RecoveryPointRef.ID, strings.ToLower(passed))
}

// stepKind is a step's name without its index: restore for restore-2.
func stepKind(name string) string {
	if i := strings.LastIndexByte(name, '-'); i > 0 {
		if _, err := strconv.Atoi(name[i+1:]); err == nil {
			return name[:i]
		}
	}
	return name
}
