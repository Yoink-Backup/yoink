// A point request records an isolated restore under the caller's Kubernetes identity.
package online

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// PointRequest selects an immutable recovery point of a registered DataSet and names this restore attempt.
type PointRequest struct {
	// Point is the recovery point's ID; empty for a restore test of the newest sealed point (NewestPoint).
	Namespace, DataSet, Name, Point, Mode string
	// Reason is why the person asks, in their words: required for a restore beside the live data or a recover
	// (ReasonRequired).
	Reason string
	// SkipFinalPoint is a recover's: it takes no final point of the subject before it overwrites it.
	SkipFinalPoint bool
	// Stopped is a recover's: the workloads its command stopped, which the Restore keeps (api.StoppedWorkloads).
	Stopped []StoppedWorkload
	// When a caller selected a displayed registration, preserve that selection across admission.
	ExpectedCluster   string
	DataSetUID        string
	DataSetGeneration int64
}

// Validate checks the namespace, request and DataSet names and isolated restore selection.
func (r PointRequest) Validate() error {
	if len(validation.IsDNS1123Label(r.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(r.Name)) != 0 || len(validation.IsDNS1123Subdomain(r.DataSet)) != 0 {
		return errors.New("provide a Kubernetes namespace, DataSet name and Restore request name")
	}
	if (r.DataSetUID == "") != (r.DataSetGeneration == 0) || r.DataSetGeneration < 0 {
		return errors.New("a pinned DataSet needs its UID and positive generation")
	}
	if (r.Point == "" && r.Mode != api.ModeDrill) || len(r.Point) > 256 || strings.IndexFunc(r.Point, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) >= 0 {
		return errors.New("provide one immutable recovery point ID of up to 256 bytes without whitespace or control characters; only a restore test may leave it out for the newest sealed point")
	}
	if r.Mode != api.ModeDrill && r.Mode != api.ModeBeside && r.Mode != api.ModeRecover {
		return errors.New("a procedure restore uses drill, beside or recover")
	}
	if r.SkipFinalPoint && r.Mode != api.ModeRecover {
		return errors.New("only a recover skips its final point")
	}
	if ReasonTooLong(r.Reason) || (ReasonRequired(r.Mode) && strings.TrimSpace(r.Reason) == "") {
		return fmt.Errorf("a restore %s needs a reason of up to %d characters", r.Mode, maxReason)
	}
	return nil
}

// Create submits one named request with the supplied client. Retrying the name cannot start a second restore.
// A restore test without a point records the newest sealed point it resolved in r.Point, so the caller can say which it
// tests.
func (r *PointRequest) Create(ctx context.Context, client dynamic.Interface) (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	gvr := pointRestores
	if r.Point == "" {
		newest, err := NewestPoint(ctx, client, r.Namespace, r.DataSet)
		if err != nil {
			return "", err
		}
		r.Point = newest
	}
	spec := map[string]any{"mode": r.Mode, "dataSetRef": map[string]any{"name": r.DataSet}, "recoveryPointRef": map[string]any{"id": r.Point}}
	if r.Reason != "" {
		spec["reason"] = r.Reason
	}
	if r.SkipFinalPoint {
		spec["finalPoint"] = api.FinalPointSkip
	}
	metadata := map[string]any{"name": r.Name, "namespace": r.Namespace}
	if len(r.Stopped) > 0 {
		raw, err := json.Marshal(r.Stopped)
		if err != nil {
			return "", err
		}
		metadata["annotations"] = map[string]any{api.Key(api.StoppedWorkloads): string(raw)}
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr.GroupVersion().String(), "kind": "Restore",
		"metadata": metadata,
		"spec":     spec,
	}}
	requests := client.Resource(gvr).Namespace(r.Namespace)
	if r.DataSetUID != "" || r.ExpectedCluster != "" {
		// Get the complete admission binding for this caller. Sending it back during the real
		// create also rejects a source change between the two API calls.
		preview, err := requests.Create(ctx, obj, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}, FieldValidation: metav1.FieldValidationStrict})
		if err != nil {
			return "", err
		}
		var admitted api.StoredRestore
		if err := api.Decode(preview.Object, &admitted.Spec, "spec"); err != nil {
			return "", err
		}
		binding := admitted.Spec.Authorization
		if r.ExpectedCluster != "" && binding.Cluster != r.ExpectedCluster {
			return "", apierrors.NewConflict(gvr.GroupResource(), r.Name, errors.New("admission identified a different target cluster"))
		}
		registrationChanged := r.DataSetUID != "" && (binding.DataSetUID != r.DataSetUID || binding.DataSetGeneration != r.DataSetGeneration)
		if registrationChanged || binding.DataSetUID == "" || binding.DataSetGeneration < 1 || binding.SubjectUID == "" || binding.Cluster == "" || binding.RequestedBy == "" ||
			binding.Store.APIVersion == "" || binding.Store.Kind == "" || binding.Store.Name == "" {
			return "", apierrors.NewConflict(gvr.GroupResource(), r.Name, errors.New("admission did not confirm the selected DataSet registration"))
		}
		auth, err := api.Encode(&binding)
		if err != nil {
			return "", err
		}
		if err := unstructured.SetNestedMap(obj.Object, auth, "spec", "authorization"); err != nil {
			return "", err
		}
	}
	created, err := requests.Create(ctx, obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
	if err != nil {
		return "", err
	}
	return created.GetName(), nil
}
