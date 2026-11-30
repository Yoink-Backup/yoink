package offline

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

var backups = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "backups"}

var unsafeObjectName = regexp.MustCompile(`[^a-z0-9-]+`)

// backupStep asks the source for a Backup of each data set with the person's identity, as `yoink backup` does, and
// waits until each is sealed; it records the points, and with final the run's final points, which later steps take
// as point final. A resumed step finds its Backups again by the names the run gave them.
func (r *SwitchoverSteps) backupStep(ctx context.Context, e *switchover.Engine, ref switchover.StepRef, s v1alpha2.SwitchoverPlanStep, rec *switchover.StepRecord) error {
	binding := e.Bundle().Plan.Spec.Source.APIBinding
	if binding == "" {
		return fmt.Errorf("a backup step needs the source's API binding (spec.source.apiBinding)")
	}
	keys, err := e.Keys(binding)
	if err != nil {
		return err
	}
	newClient := r.Dynamic
	if newClient == nil {
		newClient = func(keys map[string]string) (dynamic.Interface, error) {
			cfg, err := switchover.RESTConfig(keys)
			if err != nil {
				return nil, err
			}
			return dynamic.NewForConfig(cfg)
		}
	}
	client, err := newClient(keys)
	if err != nil {
		return err
	}
	timeout := 2 * time.Hour
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		timeout = s.Timeout.Duration
	}
	deadline := time.Now().Add(timeout)
	for i, ds := range s.DataSets {
		namespace, dataSet, _ := strings.Cut(ds, "/")
		name := unsafeObjectName.ReplaceAllString(strings.ToLower(fmt.Sprintf("%s-%s-%d", e.Journal.ID, ref.Step, i+1)), "-")
		if len(name) > 63 {
			name = strings.TrimRight(name[:63], "-")
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/v1alpha2", "kind": "Backup",
			"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{"yoink-backup.org/switchover": e.Journal.ID}},
			"spec": map[string]any{"dataSetRef": map[string]any{"name": dataSet}, "trigger": "request",
				"reason": fmt.Sprintf("switchover %s, step %s", e.Journal.ID, ref)},
		}}
		if _, err := client.Resource(backups).Namespace(namespace).Create(ctx, obj, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("the Backup of %s: %w", ds, err)
		}
		fmt.Fprintf(e.Output(), "%s: Backup %s/%s asked for\n", ref, namespace, name)
		for {
			live, err := client.Resource(backups).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			phase, _, _ := unstructured.NestedString(live.Object, "status", "phase")
			run, _, _ := unstructured.NestedString(live.Object, "status", "point", "run")
			if phase == "Succeeded" && run != "" {
				if rec.Outputs == nil {
					rec.Outputs = map[string]string{}
				}
				rec.Outputs[ds] = run
				if s.Final {
					if e.Journal.Source.Points == nil {
						e.Journal.Source.Points = map[string]string{}
					}
					e.Journal.Source.Points[ds] = run
				}
				break
			}
			if phase == "Failed" || phase == "Stopped" {
				message, _, _ := unstructured.NestedString(live.Object, "status", "message")
				return fmt.Errorf("the Backup of %s ended %s: %s", ds, phase, message)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the Backup of %s was not sealed within %s", ds, timeout)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(r.poll()):
			}
		}
	}
	return nil
}

func (r *SwitchoverSteps) poll() time.Duration {
	if r.PollInterval > 0 {
		return r.PollInterval
	}
	return 5 * time.Second
}
