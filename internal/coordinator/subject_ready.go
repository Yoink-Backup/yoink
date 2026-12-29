package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// The first slot of a new data set waits for its subject. A store that was just created may still be provisioning when
// its first slot comes, and a capture then fails although nothing is wrong. So a scheduled Backup of a data set whose
// subject has never been Ready waits, with reason SubjectNotReady, for the subject to report Ready, and starts at the
// pass after it does; when its slot passes first it ends as SubjectNotReady and the next slot tries again. The DataSet
// records, in status.subjectReadySince, that its subject has been Ready; from then on no backup waits, and one of a
// subject that is not Ready runs and fails as any backup does. A person's Backup never waits.

// Subjects resolves a subject kind to the namespaced resource the cluster serves it as.
type Subjects func(apiVersion, kind string) (schema.GroupVersionResource, error)

// readiness is what Kubernetes reports of a subject's readiness: whether it is Ready, since when, and why not.
type readiness struct {
	Ready bool
	Since time.Time
	Why   string
}

// readinessOf reads the readiness a subject reports itself, as generic tools read it: not Ready while it is being
// deleted, while its controller has not observed its current generation (status.observedGeneration, or its Ready
// condition's), or while its Ready condition is not True. A kind that reports no Ready condition has nothing to wait
// for. now stands for since when it is Ready where its condition says no time.
func readinessOf(obj *unstructured.Unstructured, now time.Time) readiness {
	if obj.GetDeletionTimestamp() != nil {
		return readiness{Why: "it is being deleted"}
	}
	generation := obj.GetGeneration()
	if observed, found, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration"); found && observed < generation {
		return readiness{Why: fmt.Sprintf("its controller has not caught up: status.observedGeneration %d is behind generation %d", observed, generation)}
	}
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conditions {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != "Ready" {
			continue
		}
		status, _ := m["status"].(string)
		if observed, ok := m["observedGeneration"].(int64); ok && observed < generation {
			return readiness{Why: fmt.Sprintf("condition Ready describes generation %d, not %d", observed, generation)}
		}
		if status != "True" {
			why := "condition Ready is " + cmp.Or(status, "unset")
			reason, _ := m["reason"].(string)
			message, _ := m["message"].(string)
			switch {
			case reason != "" && message != "":
				why += fmt.Sprintf(" (%s: %s)", reason, message)
			case reason != "" || message != "":
				why += fmt.Sprintf(" (%s%s)", reason, message)
			}
			return readiness{Why: why}
		}
		since := now
		if at, _ := m["lastTransitionTime"].(string); at != "" {
			if t, err := time.Parse(time.RFC3339, at); err == nil {
				since = t
			}
		}
		return readiness{Ready: true, Since: since}
	}
	if why := rolloutPending(obj); why != "" {
		return readiness{Why: why}
	}
	return readiness{Ready: true, Since: now}
}

// reportsReady reports whether an object has a Ready condition, whatever its status.
func reportsReady(obj *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == "Ready"
	})
}

// rolloutPending says why a workload of Kubernetes' own kinds, which report no Ready condition, has not rolled out, as
// generic tools read its status: a Deployment until every replica is updated and available and no old one is left, a
// StatefulSet until every replica is updated and ready, a DaemonSet until every scheduled Pod is updated and ready, a
// Job until it completed. "" for one that has, and for any other kind.
func rolloutPending(obj *unstructured.Unstructured) string {
	count := func(path ...string) int64 {
		n, _, _ := unstructured.NestedInt64(obj.Object, path...)
		return n
	}
	desired := int64(1)
	if n, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas"); found {
		desired = n
	}
	group, _, _ := strings.Cut(obj.GetAPIVersion(), "/")
	switch {
	case group == "apps" && obj.GetKind() == "Deployment":
		switch {
		case count("status", "updatedReplicas") < desired:
			return fmt.Sprintf("its rollout is not done: %d of %d replicas updated", count("status", "updatedReplicas"), desired)
		case count("status", "replicas") > desired:
			return fmt.Sprintf("its rollout is not done: %d old replicas are left", count("status", "replicas")-desired)
		case count("status", "availableReplicas") < desired:
			return fmt.Sprintf("%d of %d replicas available", count("status", "availableReplicas"), desired)
		}
	case group == "apps" && obj.GetKind() == "StatefulSet":
		current, _, _ := unstructured.NestedString(obj.Object, "status", "currentRevision")
		update, _, _ := unstructured.NestedString(obj.Object, "status", "updateRevision")
		switch {
		case count("status", "updatedReplicas") < desired || (update != "" && current != update):
			return fmt.Sprintf("its rollout is not done: %d of %d replicas updated", count("status", "updatedReplicas"), desired)
		case count("status", "readyReplicas") < desired:
			return fmt.Sprintf("%d of %d replicas ready", count("status", "readyReplicas"), desired)
		}
	case group == "apps" && obj.GetKind() == "DaemonSet":
		scheduled := count("status", "desiredNumberScheduled")
		if count("status", "updatedNumberScheduled") < scheduled || count("status", "numberReady") < scheduled {
			return fmt.Sprintf("%d of %d scheduled Pods updated and ready", min(count("status", "updatedNumberScheduled"), count("status", "numberReady")), scheduled)
		}
	case group == "batch" && obj.GetKind() == "Job":
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		for _, c := range conditions {
			if m, ok := c.(map[string]any); ok && m["type"] == "Complete" && m["status"] == "True" {
				return ""
			}
		}
		return "it has not completed"
	}
	return ""
}

// subjectReadiness reads the readiness of a DataSet's subject in its namespace. A subject that does not exist is not
// Ready.
func subjectReadiness(ctx context.Context, platform dynamic.Interface, resolve Subjects, namespace string, ref api.StoreRef, now time.Time) (readiness, error) {
	gvr, err := resolve(ref.APIVersion, ref.Kind)
	if err != nil {
		return readiness{}, err
	}
	obj, err := platform.Resource(gvr).Namespace(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return readiness{Why: "it does not exist"}, nil
	}
	if err != nil {
		return readiness{}, err
	}
	return readinessOf(obj, now), nil
}

// dataSetReadiness reads whether a DataSet's subject and each of its readiness refs (spec.readinessRefs) are Ready in
// its namespace, all of them, since the latest of their times; Why names the first that is not and says why.
func dataSetReadiness(ctx context.Context, platform dynamic.Interface, resolve Subjects, ds *unstructured.Unstructured, now time.Time) (readiness, error) {
	all := readiness{Ready: true}
	for _, ref := range append([]api.StoreRef{dataSetSubject(ds)}, readinessRefs(ds)...) {
		if ref.Name == "" {
			continue
		}
		ready, err := subjectReadiness(ctx, platform, resolve, ds.GetNamespace(), ref, now)
		if err != nil {
			return readiness{}, fmt.Errorf("read the readiness of %s %s: %w", ref.Kind, ref.Name, err)
		}
		if !ready.Ready {
			return readiness{Why: fmt.Sprintf("%s %s is not Ready: %s", ref.Kind, ref.Name, ready.Why)}, nil
		}
		if ready.Since.After(all.Since) {
			all.Since = ready.Since
		}
	}
	return all, nil
}

// readinessRefs are the objects besides its subject that a DataSet's first backup waits for (spec.readinessRefs).
func readinessRefs(ds *unstructured.Unstructured) []api.StoreRef {
	var spec struct {
		ReadinessRefs []api.StoreRef `json:"readinessRefs"`
	}
	_ = api.Decode(ds.Object, &spec, "spec")
	return spec.ReadinessRefs
}

// subjectRecord is what the coordinator writes into a DataSet's status of its subject's readiness.
type subjectRecord struct {
	SubjectReadySince string `json:"subjectReadySince,omitempty"`
}

// recordSubjectReady writes when the DataSet's subject was first seen Ready, unless the DataSet holds it already.
func recordSubjectReady(ctx context.Context, platform dynamic.Interface, ds *unstructured.Unstructured, since time.Time) error {
	if subjectWasReady(ds) {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"status": subjectRecord{SubjectReadySince: since.UTC().Format(time.RFC3339)}})
	if err != nil {
		return err
	}
	saved, err := platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Patch(ctx, ds.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: "yoink-subject-readiness"}, "status")
	if err != nil {
		return fmt.Errorf("record that the subject of DataSet %s/%s has been Ready: %w", ds.GetNamespace(), ds.GetName(), err)
	}
	ds.Object = saved.Object
	return nil
}

// subjectWasReady reports whether the DataSet records that its subject has been Ready.
func subjectWasReady(ds *unstructured.Unstructured) bool {
	since, _, _ := unstructured.NestedString(ds.Object, "status", "subjectReadySince")
	return since != ""
}

// firstSlotWaits reports whether a scheduled backup of the DataSet may still wait for its subject: its subject has
// never been Ready as far as the DataSet records it, and the data set has no point, which a subject that was never
// ready could not have given. A data set registered before the platform recorded readiness keeps its points and so
// never waits.
func firstSlotWaits(ds *unstructured.Unstructured, newestPoint string) bool {
	if subjectWasReady(ds) || newestPoint != "" {
		return false
	}
	locations, _, _ := unstructured.NestedSlice(ds.Object, "status", "locations")
	for _, l := range locations {
		if m, ok := l.(map[string]any); ok && m["newest"] != nil && m["newest"] != "" {
			return false
		}
	}
	return true
}

// dataSetSubject is the subject a DataSet's spec binds; empty for one without.
func dataSetSubject(ds *unstructured.Unstructured) api.StoreRef {
	var spec struct {
		SubjectRef api.StoreRef `json:"subjectRef"`
	}
	_ = api.Decode(ds.Object, &spec, "spec")
	return spec.SubjectRef
}

// awaitSubject decides, for a scheduled Backup that has not started, whether it waits for its subject. It returns true
// when the Backup waits or ended as SubjectNotReady, having recorded which; false when the run goes on. A subject that
// is Ready is recorded as such on the DataSet.
func (r *Runner) awaitSubject(ctx context.Context, backup *unstructured.Unstructured, spec runSpec, status *RunStatus) (bool, error) {
	if spec.Trigger != "schedule" || spec.Schedule == nil {
		return false, nil
	}
	ns := backup.GetNamespace()
	ds, err := r.Platform.Resource(api.DataSets).Namespace(ns).Get(ctx, spec.DataSetRef.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil // freezing the declarations says that the DataSet is gone
	}
	if err != nil {
		return false, err
	}
	subject := dataSetSubject(ds)
	if subject.Name == "" {
		return false, nil
	}
	runs, err := r.Platform.Resource(Backups).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	if !firstSlotWaits(ds, api.NewestPoint(runs.Items, ns, spec.DataSetRef.Name)) {
		return false, nil
	}
	now := r.Now()
	ready, err := dataSetReadiness(ctx, r.Platform, r.Registrations.StoreResource, ds, now)
	if err != nil {
		return false, err
	}
	if ready.Ready {
		return false, recordSubjectReady(ctx, r.Platform, ds, ready.Since)
	}
	end := spec.Schedule.Slot.Time
	if every, err := api.ParseCadence(spec.Schedule.Every); err == nil {
		end = end.Add(every)
	}
	what := ready.Why
	if !now.Before(end) {
		finished := metav1.NewTime(now)
		status.Phase, status.Reason, status.FinishedAt = PhaseSubjectNotReady, string(failure.SubjectNotReady), &finished
		status.Message = fmt.Sprintf("the first backup of data set %s did not run: its slot ended at %s while %s; the next slot waits for it again",
			spec.DataSetRef.Name, end.UTC().Format(time.RFC3339), what)
		return true, r.writeStatus(ctx, backup, *status)
	}
	message := fmt.Sprintf("the first backup of data set %s waits for its subject, which has never been Ready with what it needs: %s; it starts once all of them are Ready, or ends as SubjectNotReady at %s",
		spec.DataSetRef.Name, what, end.UTC().Format(time.RFC3339))
	if status.Reason == string(failure.SubjectNotReady) && status.Message == message {
		return true, nil
	}
	status.Reason, status.Message = string(failure.SubjectNotReady), message
	return true, r.writeStatus(ctx, backup, *status)
}

// waitsForSubject reports whether a Backup has not started because it waits for its subject.
func waitsForSubject(status RunStatus) bool {
	return status.Phase == "" && status.Reason == string(failure.SubjectNotReady)
}
