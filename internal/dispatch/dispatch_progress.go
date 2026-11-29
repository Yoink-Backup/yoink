package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// Only the Job controller's timestamps and final conditions describe execution.
// A completed Job alone cannot attest a usable recovery point or a verified target.
func jobProgress(job *batch.Job, name string) api.Step {
	s := api.Step{Name: name, Started: job.Status.StartTime, Message: fmt.Sprintf("Job %s/%s (UID %s)", job.Namespace, job.Name, job.UID)}
	if s.Started != nil {
		s.State = api.Running
	}
	for _, c := range job.Status.Conditions {
		if c.Status != core.ConditionTrue {
			continue
		}
		switch c.Type {
		case batch.JobFailed:
			s.State = api.Failed
		case batch.JobComplete:
			s.State = api.Succeeded
		default:
			continue
		}
		if !c.LastTransitionTime.IsZero() {
			s.Finished = c.LastTransitionTime.DeepCopy()
		}
		return s
	}
	return s
}

func mergeJobProgress(obj *unstructured.Unstructured, run string, step api.Step) (bool, error) {
	var current api.RestoreStatus
	if err := api.Decode(obj.Object, &current, "status"); err != nil {
		return false, err
	}
	if current.Run != "" && current.Run != run {
		return false, errors.New("restore already belongs to another run")
	}
	entries, _, err := unstructured.NestedSlice(obj.Object, "status", "steps")
	if err != nil {
		return false, err
	}
	item, err := api.Encode(&step)
	if err != nil {
		return false, err
	}
	index := len(entries)
	for i, prev := range current.Steps {
		if prev.Name != step.Name {
			continue
		}
		if prev.Message != step.Message {
			return false, errors.New("restore step belongs to another Job")
		}
		if reflect.DeepEqual(item, entries[i]) {
			return false, nil
		}
		if prev.State == api.Succeeded || prev.State == api.Failed {
			return false, errors.New("restore step already has a terminal result")
		}
		index = i
		break
	}
	switch current.Phase {
	case "", api.RestorePending, api.RestoreRestoring:
	default:
		return false, errors.New("restore is no longer accepting progress")
	}
	if index < len(entries) {
		entries[index] = item
	} else {
		entries = append(entries, item)
	}
	phase := api.RestoreRestoring
	if step.State == api.Failed {
		phase = api.Failed
	}
	// Preserve status fields owned by other controllers, including future fields.
	for k, v := range map[string]any{"steps": entries, "run": run, "phase": phase, "observedGeneration": obj.GetGeneration()} {
		if err := unstructured.SetNestedField(obj.Object, v, "status", k); err != nil {
			return false, err
		}
	}
	return true, nil
}

// Read the Job afresh after transient API failures, including a lost response to a status write.
func pollJobProgress(ctx context.Context, interval time.Duration, observe wait.ConditionWithContextFunc) error {
	return wait.PollUntilContextCancel(ctx, interval, true, func(ctx context.Context) (bool, error) {
		done, err := observe(ctx)
		var networkError net.Error
		if apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTooManyRequests(err) ||
			utilnet.IsConnectionReset(err) || utilnet.IsConnectionRefused(err) || utilnet.IsHTTP2ConnectionLost(err) || utilnet.IsProbableEOF(err) || (errors.As(err, &networkError) && networkError.Timeout()) {
			return false, nil
		}
		return done, err
	})
}

func (a *Approval) Follow(ctx context.Context, coreClient kubernetes.Interface, platform dynamic.Interface, pin string, steps []procedure.Step) error {
	if len(steps) == 0 {
		return errors.New("an approval follows at least one step")
	}
	step := steps[0]
	jobs := coreClient.BatchV1().Jobs(a.Job.Namespace)
	request := *a.RestoreRequest
	restores := platform.Resource(api.Restores).Namespace(request.Metadata.Namespace)
	label := fmt.Sprintf("%s step %d", step.Phase, step.Index)
	if len(steps) > 1 {
		label = fmt.Sprintf("%s steps %d-%d", step.Phase, step.Index, steps[len(steps)-1].Index)
	}
	var reported string
	return pollJobProgress(ctx, 2*time.Second, func(ctx context.Context) (bool, error) {
		j, err := jobs.Get(ctx, a.Job.Name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if j.UID != a.Job.UID || j.DeletionTimestamp != nil || j.Annotations[api.Key("dispatch-approval")] != pin || j.Spec.Suspend == nil || *j.Spec.Suspend {
			return false, errors.New("job is no longer the released attempt")
		}
		observed := jobProgress(j, label)
		if observed.State == "" || observed.State == reported {
			return false, nil
		}
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			o, err := restores.Get(ctx, request.Metadata.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if err := validateStoredRequest(o, request); err != nil {
				return err
			}
			changed, err := mergeJobProgress(o, step.RunID, observed)
			if err != nil || !changed {
				return err
			}
			_, err = restores.UpdateStatus(ctx, o, metav1.UpdateOptions{FieldManager: "yoink-procedure-progress"})
			return err
		})
		if err != nil {
			return false, err
		}
		reported = observed.State
		if reported == api.Failed {
			return false, errors.New("procedure Job failed")
		}
		return reported == api.Succeeded, nil
	})
}
