package dispatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestReportKeepsIndependentStepsAndNeverCertifiesAWholeRecovery(t *testing.T) {
	now := metav1.NewTime(time.Date(2026, 10, 12, 5, 0, 0, 0, time.UTC))
	obj := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{map[string]any{"type": "Existing"}}}}}
	obj.SetGeneration(2)
	job := batch.Job{ObjectMeta: metav1.ObjectMeta{Name: "attempt", Namespace: "runspace", UID: "approved"}, Status: batch.JobStatus{StartTime: &now}}
	apply := func(label string) (bool, error) {
		return mergeJobProgress(obj, "run", jobProgress(&job, label))
	}
	if changed, err := apply("restore step 1"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, err := apply("restore step 1"); err != nil || changed {
		t.Fatal("identical poll", changed, err)
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue, LastTransitionTime: now}}
	if changed, err := apply("restore step 1"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if changed, err := apply("verify step 1"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	var status api.RestoreStatus
	if err := api.Decode(obj.Object, &status, "status"); err != nil || status.Phase != api.RestoreRestoring || len(status.Steps) != 2 || status.Steps[1].State != api.Succeeded || len(status.Conditions) != 1 {
		t.Fatal(status, err)
	}
	job.Status.Conditions = nil
	if _, err := apply("verify step 1"); err == nil {
		t.Fatal("terminal step regressed")
	}
	job.UID = "replacement"
	if _, err := apply("verify step 1"); err == nil {
		t.Fatal("replacement attempt overwrote step")
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, LastTransitionTime: now, Message: "private diagnostic"}}
	step := jobProgress(&job, "verify step 2")
	if step.State != api.Failed || step.Message == "private diagnostic" {
		t.Fatal(step)
	}
	if _, err := mergeJobProgress(obj, "another-run", step); err == nil {
		t.Fatal("mixed runs")
	}
	if _, err := apply("verify step 2"); err != nil {
		t.Fatal(err)
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if phase != api.Failed {
		t.Fatal(phase)
	}
	if changed, err := apply("verify step 2"); err != nil || changed {
		t.Fatal("retry after failure", changed, err)
	}
	job.Status.StartTime = nil
	job.Status.Conditions = nil
	if observed := jobProgress(&job, "verify step 3"); observed.State != "" {
		t.Fatal("reported work before Job started", observed)
	}
}

func TestProgressObservationSurvivesAPIInterruption(t *testing.T) {
	permanent := errors.New("request identity changed")
	for _, last := range []error{nil, permanent} {
		calls := 0
		err := pollJobProgress(t.Context(), time.Millisecond, func(context.Context) (bool, error) {
			calls++
			switch calls {
			case 1:
				return false, apierrors.NewServiceUnavailable("disconnected")
			case 2:
				return false, apierrors.NewTooManyRequests("busy", 0)
			default:
				return last == nil, last
			}
		})
		if calls != 3 || !errors.Is(err, last) {
			t.Fatal(calls, err)
		}
	}
}
