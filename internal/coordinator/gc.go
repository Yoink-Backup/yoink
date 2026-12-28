package coordinator

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"

	core "k8s.io/api/core/v1"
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
// run secrets and recovery holds that are no longer in use, and the never released step Jobs of finished runs
// (collectUnreleased). Kubernetes cannot garbage-collect them by owner,
// since a Backup or Restore lives in another namespace. A finished run's catalog and approvals, and the plans of its
// steps, go as soon as it ended (collectFinished): a kept run must not keep them in the cluster's store.
func (r *Runner) CollectJournal(ctx context.Context) error {
	// List the holds before their owners so a newly started recovery cannot look abandoned.
	holds, holdErr := r.Kube.CoreV1().ConfigMaps(r.Journal).List(ctx, metav1.ListOptions{LabelSelector: LabelRecoverHold + "=true," + api.Key("run")})
	live := map[string]bool{}
	finished := map[string]finishedRun{}
	var running []string // the Restores that have not ended
	for _, kind := range []schema.GroupVersionResource{Backups, Restores} {
		runs, err := r.Platform.Resource(kind).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		for _, b := range runs.Items {
			uid := string(b.GetUID())
			live[uid] = true
			phase, _, _ := unstructured.NestedString(b.Object, "status", "phase")
			switch {
			case kind == Backups && terminal(phase):
				finished[uid] = finishedRun{namespace: b.GetNamespace(), seal: sealJobName(&b)}
			case kind == Restores && api.RestoreFinished(phase):
				finished[uid] = finishedRun{namespace: b.GetNamespace()}
			case kind == Restores:
				running = append(running, uid)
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
		uid := s.Labels[api.Key("run")]
		switch run, ended := finished[uid]; {
		case !live[uid]:
			errs = append(errs, ignoreGone(r.Kube.CoreV1().Secrets(r.Journal).Delete(ctx, s.Name, metav1.DeleteOptions{})))
		case ended:
			run.records = append(run.records, s.Name)
			finished[uid] = run
		}
	}
	for _, run := range finished {
		errs = append(errs, r.collectFinished(ctx, run))
	}
	errs = append(errs, r.collectUnreleased(ctx, finished))
	leases, err := r.Kube.CoordinationV1().Leases(r.Journal).List(ctx, selector)
	if err != nil {
		return err
	}
	for _, l := range leases.Items {
		if !live[l.Labels[api.Key("run")]] {
			errs = append(errs, ignoreGone(r.Kube.CoordinationV1().Leases(r.Journal).Delete(ctx, l.Name, metav1.DeleteOptions{})))
		}
	}
	if holdErr != nil {
		errs = append(errs, holdErr)
	} else {
		for _, hold := range holds.Items {
			uid := hold.Labels[api.Key("run")]
			if uid != "" && hold.Name == recoverHoldName(uid) && !slices.Contains(running, uid) {
				errs = append(errs, r.collectRecoverHold(ctx, &hold, uid))
			}
		}
	}
	errs = append(errs, r.collectRunSecrets(ctx, running))
	return errors.Join(errs...)
}

// finishedRun is a finished Backup or Restore as the journal collection sees it: its namespace, its seal's name (a
// Backup's) and the names of the journal records it still has.
type finishedRun struct {
	namespace, seal string
	records         []string
}

// collectFinished removes what a finished run's steps needed only while they ran: the plan of each released step
// group, named like the group's Job and approval, the seal's plan, and then its journal records (its frozen catalog
// and the approvals). Nothing releases a finished run's steps again, and its point carries the catalog. Each plan goes
// before the approval that names it, so a plan that stays keeps its approval and a later pass removes both. A run
// without records has nothing left to remove, so a finished run costs one pass.
func (r *Runner) collectFinished(ctx context.Context, run finishedRun) error {
	if len(run.records) == 0 {
		return nil
	}
	plans := r.Kube.CoreV1().ConfigMaps(run.namespace)
	var errs []error
	if run.seal != "" {
		errs = append(errs, ignoreGone(plans.Delete(ctx, run.seal, metav1.DeleteOptions{})))
	}
	for _, name := range run.records {
		if job, ok := strings.CutSuffix(name, approvalSuffix); ok {
			errs = append(errs, ignoreGone(plans.Delete(ctx, job, metav1.DeleteOptions{})))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, name := range run.records {
		errs = append(errs, ignoreGone(r.Kube.CoreV1().Secrets(r.Journal).Delete(ctx, name, metav1.DeleteOptions{})))
	}
	return errors.Join(errs...)
}

// collectUnreleased removes the step Jobs of finished runs that were never released, and with each the copies it was
// given: a run that fails between preparing a Job and releasing it leaves them suspended, and nothing releases them
// afterwards. It goes by the Jobs rather than the runs' recorded steps, since a failed Restore records none for a
// group it could not release. A Job that was released stays with its run.
func (r *Runner) collectUnreleased(ctx context.Context, finished map[string]finishedRun) error {
	jobs, err := r.Kube.BatchV1().Jobs("").List(ctx, metav1.ListOptions{LabelSelector: api.Key("run") + "," + api.Key("step")})
	if err != nil {
		return err
	}
	background := metav1.DeletePropagationBackground
	var errs []error
	for i := range jobs.Items {
		job := &jobs.Items[i]
		uid := job.Labels[api.Key("run")]
		run, ended := finished[uid]
		owner := metav1.GetControllerOf(job)
		if !ended || job.Namespace != run.namespace || owner == nil || string(owner.UID) != uid || !dispatch.Unreleased(job) {
			continue
		}
		// the preconditions keep a Job that changed since the listing
		err := r.Kube.BatchV1().Jobs(job.Namespace).Delete(ctx, job.Name, metav1.DeleteOptions{PropagationPolicy: &background,
			Preconditions: &metav1.Preconditions{UID: &job.UID, ResourceVersion: &job.ResourceVersion}})
		if err == nil {
			err = r.releaseGranted(ctx, job.Namespace, job.Name)
		}
		errs = append(errs, ignoreGone(err))
	}
	return errors.Join(errs...)
}

// collectRecoverHold releases an abandoned hold only after the run's Jobs can no longer start a writer
// and its Pods have finished. Garbage collection of a deleted Restore's dependents is asynchronous.
func (r *Runner) collectRecoverHold(ctx context.Context, hold *core.ConfigMap, uid string) error {
	ns := hold.Data["namespace"]
	if ns == "" {
		return nil
	}
	selector := metav1.ListOptions{LabelSelector: api.Key("run") + "=" + uid}
	jobs, err := r.Kube.BatchV1().Jobs(ns).List(ctx, selector)
	if err != nil {
		return err
	}
	for i := range jobs.Items {
		if terminalJobCondition(&jobs.Items[i]) == nil {
			return nil
		}
	}
	pods, err := r.Kube.CoreV1().Pods(ns).List(ctx, selector)
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != core.PodSucceeded && pod.Status.Phase != core.PodFailed {
			return nil
		}
	}
	return ignoreGone(r.Kube.CoreV1().ConfigMaps(r.Journal).Delete(ctx, hold.Name, metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(hold.UID))}))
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

// prune keeps the newest History finished Backups of each outcome per DataSet and deletes the older ones. A Backup
// whose sealed point a change test's restore test has not finished with is kept beyond History (drilledByChangeTests).
func (s *Scheduler) prune(ctx context.Context, runs []unstructured.Unstructured) error {
	drilled, err := s.drilledByChangeTests(ctx)
	if err != nil {
		return err
	}
	return s.pruneRuns(ctx, Backups, runs, func(b unstructured.Unstructured) (string, string, bool) {
		var spec runSpec
		var status RunStatus
		if api.Decode(b.Object, &spec, "spec") != nil || api.Decode(b.Object, &status, "status") != nil || !terminal(status.Phase) ||
			s.currentSlot(b) || (status.Point != nil && drilled[b.GetNamespace()+"/"+spec.DataSetRef.Name+"/"+status.Point.ID]) {
			return "", "", false
		}
		return spec.DataSetRef.Name, kept(status.Phase), true
	})
}

// drilledByChangeTests are the points (<namespace>/<DataSet>/<point>) that a change test's restore test names and has
// not finished with: the change test of a DataSet of sealed points tests a restore of the point its own capture sealed
// and reads both side by side, so that Backup stays until the restore test ended.
func (s *Scheduler) drilledByChangeTests(ctx context.Context) (map[string]bool, error) {
	list, err := s.Platform.Resource(Restores).List(ctx, metav1.ListOptions{LabelSelector: api.Key("scheduled") + "=" + changeTestScheduled})
	if err != nil {
		return nil, err
	}
	drilled := map[string]bool{}
	for _, r := range list.Items {
		phase, _, _ := unstructured.NestedString(r.Object, "status", "phase")
		dataSet, _, _ := unstructured.NestedString(r.Object, "spec", "dataSetRef", "name")
		point, _, _ := unstructured.NestedString(r.Object, "spec", "recoveryPointRef", "id")
		if point != "" && !api.RestoreFinished(phase) {
			drilled[r.GetNamespace()+"/"+dataSet+"/"+point] = true
		}
	}
	return drilled, nil
}

// pruneTests keeps the newest History finished scheduled restore tests of each outcome per DataSet. A person's Restores
// are theirs to keep or delete, and a restore test of an external point that left a copy at the points' maker stays
// until a person deletes it: it says why the copy is still there (the DataSet keeps the warning either way).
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
