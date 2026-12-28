package coordinator

import (
	"errors"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kt "k8s.io/client-go/testing"
)

// pass collects as the coordinator's next pass does.
func (e *env) pass() {
	e.t.Helper()
	if err := e.runner().CollectJournal(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
}

// failAtRelease fails the env's Backup at the release check, after its step's Job and copies exist.
func failAtRelease(e *env) (job string, message string) {
	e.t.Helper()
	e.reg.captureErr = failure.Classed(failure.CaptureInputUpdated, errors.New("input version changed"))
	if err := e.reconcile(); err != nil {
		e.t.Fatal(err)
	}
	s := e.status()
	if s.Phase != PhaseFailed || len(s.Steps) != 1 {
		e.t.Fatalf("want a run that failed at its release: %+v", s)
	}
	return s.Steps[0].Job, s.Message
}

func (e *env) hasJob(name string) bool {
	e.t.Helper()
	_, err := e.kube.BatchV1().Jobs("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
	return err == nil
}

func (e *env) hasSecret(name string) bool {
	e.t.Helper()
	_, err := e.kube.CoreV1().Secrets("shop").Get(e.t.Context(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		e.t.Fatal(err)
	}
	return err == nil
}

func TestTheNeverReleasedJobOfAFailedBackupGoesWithItsCopies(t *testing.T) {
	e := newEnv(t)
	job, message := failAtRelease(e)
	if !e.hasJob(job) || !e.hasSecret(job+"-grant") {
		t.Fatal("the fixture must fail after the Job and its credential copy exist")
	}
	e.pass()
	if e.hasJob(job) {
		t.Error("the never released Job stays")
	}
	if e.hasSecret(job + "-grant") {
		t.Error("the Job's credential copy stays")
	}
	if !e.hasSecret("orders-backup-reader") {
		t.Error("the source credential must stay")
	}
	if s := e.status(); s.Phase != PhaseFailed || s.Message != message {
		t.Errorf("the Backup keeps why it failed: %+v", s)
	}
	// later passes find the run's records gone, and nothing left to do
	e.pass()
}

func TestAFailedRemovalOfANeverReleasedJobIsRetried(t *testing.T) {
	e := newEnv(t)
	job, message := failAtRelease(e)
	outage := true
	e.kube.PrependReactor("delete", "jobs", func(kt.Action) (bool, kruntime.Object, error) {
		if outage {
			return true, nil, apierrors.NewServiceUnavailable("API server unavailable")
		}
		return false, nil, nil
	})
	if err := e.runner().CollectJournal(t.Context()); err == nil {
		t.Fatal("the failed removal must be reported")
	}
	outage = false
	e.pass()
	if e.hasJob(job) || e.hasSecret(job+"-grant") || e.status().Message != message {
		t.Fatal("the next pass must remove the Job and its copy and keep the run's message")
	}
}

func TestOnlyANeverReleasedJobOfAFinishedRunIsRemoved(t *testing.T) {
	for name, change := range map[string]func(e *env, j *batch.Job){
		"released": func(_ *env, j *batch.Job) { no := false; j.Spec.Suspend = &no },
		"release recorded": func(_ *env, j *batch.Job) {
			j.Annotations = map[string]string{api.Key("dispatch-approval"): "sha256:x"}
		},
		"started":          func(e *env, j *batch.Job) { now := metav1.NewTime(e.now); j.Status.StartTime = &now },
		"succeeded":        func(_ *env, j *batch.Job) { j.Status.Succeeded = 1 },
		"owned by another": func(_ *env, j *batch.Job) { j.OwnerReferences[0].UID = "another" },
		"of another run":   func(_ *env, j *batch.Job) { j.Labels[api.Key("run")] = "another" },
		"not a step's":     func(_ *env, j *batch.Job) { delete(j.Labels, api.Key("step")) },
		"of an unfinished run": func(e *env, _ *batch.Job) {
			b := e.get()
			b.Object["status"].(map[string]any)["phase"] = PhaseRunning
			if _, err := e.platform.Resource(Backups).Namespace("shop").UpdateStatus(t.Context(), b, metav1.UpdateOptions{}); err != nil {
				e.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			job, _ := failAtRelease(e)
			j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			change(e, j)
			if err := e.kube.Tracker().Update(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "jobs"}, j, "shop"); err != nil {
				t.Fatal(err)
			}
			e.pass()
			if !e.hasJob(job) {
				t.Fatal("the Job was removed")
			}
		})
	}
}

func TestTheNeverReleasedJobOfAFailedRestoreGoes(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	d := drillRun{t, e, restore, cat}
	// admission refuses to release the restore step's Job
	step := shortName(string(restore.GetUID()), "r1")
	e.kube.PrependReactor("update", "jobs", func(a kt.Action) (bool, kruntime.Object, error) {
		if a.(kt.UpdateAction).GetObject().(*batch.Job).Name == step {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, step, errors.New("refused"))
		}
		return false, nil, nil
	})
	d.reconcile()
	d.finish(shortName(string(restore.GetUID()), "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	d.reconcile()
	pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(string(restore.GetUID()), "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods("shop").UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.reconcile()
	if s := d.status(); s.Phase != api.Failed || !e.hasJob(step) {
		t.Fatalf("want a restore that failed at the release of its step: %+v", s)
	}
	e.pass()
	if e.hasJob(step) {
		t.Fatal("the never released Job stays")
	}
}

func TestATimedOutRunsReleasedStepLosesItsCopiesAndKeepsItsJob(t *testing.T) {
	e := newEnv(t)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if len(s.Steps) != 1 || s.Steps[0].State != StepReleased || !e.hasSecret(s.Steps[0].Job+"-grant") {
		t.Fatalf("want a released step with its credential copy: %+v", s)
	}
	e.now = e.now.Add(100 * time.Hour)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	e.pass()
	job := s.Steps[0].Job
	if e.status().Phase != PhaseFailed || e.hasSecret(job+"-grant") {
		t.Fatal("a failed run keeps no copy of its step's credential")
	}
	if !e.hasJob(job) {
		t.Fatal("a released Job may have run: it stays")
	}
}
