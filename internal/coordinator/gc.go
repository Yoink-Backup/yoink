package coordinator

import (
	"context"
	"errors"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// History is how many finished Backups of each outcome the scheduler keeps per DataSet. Their sealed points stay in
// the repository by its own retention; a deleted Backup takes its Jobs, plans and run volume with it. A scheduled run of
// a slot that is still current is kept beyond History: the scheduler starts a slot's run under the slot's name and takes
// an existing one as started, so a pruned one would start its slot again.
const History = 3

// CollectJournal deletes the journal's catalogs, approvals and tickets whose Backup or Restore no longer exists, and the
// run secrets of the Restores of external points that do not run. Kubernetes cannot garbage-collect them by owner,
// since a Backup or Restore lives in another namespace.
func (r *Runner) CollectJournal(ctx context.Context) error {
	live := map[string]bool{}
	var running []string // the Restores that have not ended
	for _, kind := range []schema.GroupVersionResource{Backups, Restores} {
		runs, err := r.Platform.Resource(kind).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, b := range runs.Items {
			live[string(b.GetUID())] = true
			if phase, _, _ := unstructured.NestedString(b.Object, "status", "phase"); kind == Restores && !terminal(phase) {
				running = append(running, string(b.GetUID()))
			}
		}
	}
	selector := metav1.ListOptions{LabelSelector: api.Key("run")}
	var errs []error
	secrets, err := r.Kube.CoreV1().Secrets(r.Journal).List(ctx, selector)
	if err != nil {
		return err
	}
	for _, s := range secrets.Items {
		if !live[s.Labels[api.Key("run")]] {
			errs = append(errs, ignoreGone(r.Kube.CoreV1().Secrets(r.Journal).Delete(ctx, s.Name, metav1.DeleteOptions{})))
		}
	}
	leases, err := r.Kube.CoordinationV1().Leases(r.Journal).List(ctx, selector)
	if err != nil {
		return err
	}
	for _, l := range leases.Items {
		if !live[l.Labels[api.Key("run")]] {
			errs = append(errs, ignoreGone(r.Kube.CoordinationV1().Leases(r.Journal).Delete(ctx, l.Name, metav1.DeleteOptions{})))
		}
	}
	errs = append(errs, r.collectRunSecrets(ctx, running))
	return errors.Join(errs...)
}

func ignoreGone(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// kept is the outcome a finished run is kept under: a stopped run with the failed ones, so a person's stops never push out
// the successful runs.
func kept(phase string) string {
	if phase == api.RunStopped {
		return api.RunFailed
	}
	return phase
}

// prune keeps the newest History finished Backups of each outcome per DataSet and deletes the older ones.
func (s *Scheduler) prune(ctx context.Context, runs []unstructured.Unstructured) error {
	return s.pruneRuns(ctx, Backups, runs, func(b unstructured.Unstructured) (string, string, bool) {
		var spec runSpec
		var status RunStatus
		if api.Decode(b.Object, &spec, "spec") != nil || api.Decode(b.Object, &status, "status") != nil || !terminal(status.Phase) ||
			s.currentSlot(b) {
			return "", "", false
		}
		return spec.DataSetRef.Name, kept(status.Phase), true
	})
}

// pruneTests keeps the newest History finished scheduled drills of each outcome per DataSet. A person's Restores are
// theirs to keep or delete, and a drill of an external point that left a copy at the points' maker stays until a
// person deletes it: it says why the copy is still there (the DataSet keeps the warning either way).
func (s *Scheduler) pruneTests(ctx context.Context) error {
	list, err := s.Platform.Resource(Restores).List(ctx, metav1.ListOptions{LabelSelector: api.Key("scheduled") + "=restore-test"})
	if err != nil {
		return err
	}
	return s.pruneRuns(ctx, Restores, list.Items, func(r unstructured.Unstructured) (string, string, bool) {
		var spec restoreSpec
		var status restoreStatus
		if api.Decode(r.Object, &spec, "spec") != nil || api.Decode(r.Object, &status, "status") != nil ||
			!api.RestoreFinished(status.Phase) || s.currentSlot(r) || (status.External != nil && status.External.Unreleased != "") {
			return "", "", false
		}
		return spec.DataSetRef.Name, kept(status.Phase), true
	})
}

func (s *Scheduler) pruneRuns(ctx context.Context, resource schema.GroupVersionResource, runs []unstructured.Unstructured, finished func(unstructured.Unstructured) (string, string, bool)) error {
	groups := map[string][]unstructured.Unstructured{}
	for _, run := range runs {
		if dataSet, outcome, ok := finished(run); ok {
			key := run.GetNamespace() + "/" + dataSet + "/" + outcome
			groups[key] = append(groups[key], run)
		}
	}
	var errs []error
	for _, list := range groups {
		slices.SortFunc(list, func(a, b unstructured.Unstructured) int {
			return b.GetCreationTimestamp().Compare(a.GetCreationTimestamp().Time)
		})
		for _, old := range list[min(History, len(list)):] {
			err := ignoreGone(s.Platform.Resource(resource).Namespace(old.GetNamespace()).Delete(ctx, old.GetName(), metav1.DeleteOptions{}))
			if err == nil {
				s.deleteStepLogs(ctx, old) // a run's StepLogs are kept as long as the run
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// currentSlot says whether a scheduled run is of a slot that has not passed: its slot and cadence, as the scheduler
// recorded them, reach beyond now.
func (s *Scheduler) currentSlot(run unstructured.Unstructured) bool {
	var schedule struct {
		Schedule *api.RunSchedule `json:"schedule"`
	}
	if api.Decode(run.Object, &schedule, "spec") != nil || schedule.Schedule == nil {
		return false
	}
	every, err := api.ParseCadence(schedule.Schedule.Every)
	return err == nil && schedule.Schedule.Slot.Add(every).After(s.Now())
}
