package enrollment

import (
	"context"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/failure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// InputPin identifies the Kubernetes object version whose binding the coordinator authorized for capture.
type InputPin struct {
	UID             types.UID `json:"uid"`
	ResourceVersion string    `json:"resourceVersion"`
}

// CaptureSubject also checks every declared input against the independently pinned capture approval.
func (c Controller) CaptureSubject(ctx context.Context, namespace, name string, pins map[string]InputPin) (RestoreSource, error) {
	return c.registeredSubject(ctx, namespace, name, func(_ *unstructured.Unstructured, spec registration) error {
		return c.checkCaptureInputs(ctx, namespace, spec.Inputs, pins)
	})
}

func (c Controller) checkCaptureInputs(ctx context.Context, namespace string, inputs map[string]subject, pins map[string]InputPin) error {
	if len(inputs) != len(pins) {
		return errors.New("capture approval must identify every registered input")
	}
	// An update must not hide another input that was replaced or cannot be checked.
	var updated error
	for key, input := range inputs {
		pin := pins[key]
		if pin.UID == "" || pin.ResourceVersion == "" {
			return fmt.Errorf("missing capture identity for input %q", key)
		}
		got, err := c.captureInput(ctx, namespace, input)
		if err != nil {
			return fmt.Errorf("read capture input %q: %w", key, err)
		}
		if got != pin {
			err := fmt.Errorf("capture input %q differs from the approved object version", key)
			if got.UID != pin.UID {
				return err
			}
			updated = failure.Classed(failure.CaptureInputUpdated, err)
		}
	}
	return updated
}

func (c Controller) captureInput(ctx context.Context, namespace string, input subject) (InputPin, error) {
	gvr, namespaced, served, err := c.discoverKind(input.APIVersion, input.Kind)
	if err != nil {
		return InputPin{}, err
	}
	if !served {
		return InputPin{}, errors.New("input API is unavailable")
	}
	scope := ""
	if namespaced {
		scope = namespace
	}
	o, err := c.Metadata.Resource(gvr).Namespace(scope).Get(ctx, input.Name, metav1.GetOptions{})
	if err != nil {
		return InputPin{}, err
	}
	if o.Name != input.Name || o.Namespace != scope || o.UID == "" || o.ResourceVersion == "" || o.DeletionTimestamp != nil {
		return InputPin{}, errors.New("missing or deleting capture input identity")
	}
	return InputPin{UID: o.UID, ResourceVersion: o.ResourceVersion}, nil
}

// StoreResource is the namespaced resource of a store kind the cluster serves, which a Restore in mode beside creates
// its new store of; a kind the cluster does not serve, or one of the cluster scope, is an error.
func (c Controller) StoreResource(apiVersion, kind string) (schema.GroupVersionResource, error) {
	gvr, namespaced, served, err := c.discoverKind(apiVersion, kind)
	if err != nil {
		return gvr, err
	}
	if !served || !namespaced {
		return schema.GroupVersionResource{}, fmt.Errorf("the cluster serves no namespaced kind %s %s", apiVersion, kind)
	}
	return gvr, nil
}

// BindingSource reads the live object a capture binding draws its credential from. It must still be the object
// whose UID the frozen catalog pinned, so a replaced subject cannot lend its credential to an older capture.
func (c Controller) BindingSource(ctx context.Context, namespace, apiVersion, kind, name string, uid types.UID) (*unstructured.Unstructured, error) {
	gvr, namespaced, served, err := c.discoverKind(apiVersion, kind)
	if err != nil {
		return nil, err
	}
	if !served {
		return nil, errors.New("binding source API is unavailable")
	}
	scope := ""
	if namespaced {
		scope = namespace
	}
	o, err := c.Platform.Resource(gvr).Namespace(scope).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if uid == "" || o.GetUID() != uid || o.GetDeletionTimestamp() != nil {
		return nil, errors.New("binding source was replaced or is being deleted")
	}
	return o, nil
}
