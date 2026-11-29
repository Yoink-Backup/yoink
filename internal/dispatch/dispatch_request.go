package dispatch

import (
	"context"
	"errors"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

func (a *Approval) checkRequestSource(step procedure.Step) error {
	r := a.RestoreRequest
	if err := r.Validate(); err != nil {
		return err
	}
	auth := r.Spec.Authorization
	if (step.Phase != "restore" && step.Phase != "verify") || r.Metadata.Namespace != step.DataSetNamespace ||
		r.Spec.DataSetRef.Name != step.DataSetName || step.RecoveryPointID != r.Spec.RecoveryPointRef.ID || auth.Cluster != a.Cluster || auth.DataSetUID != step.DataSetUID ||
		auth.DataSetGeneration != step.DataSetGeneration || auth.SubjectUID != a.SubjectUID {
		return errors.New("step differs from the original Restore registration or action")
	}
	return nil
}

func CheckStoredRequest(ctx context.Context, client dynamic.Interface, want api.StoredRestore) error {
	o, err := client.Resource(api.Restores).Namespace(want.Metadata.Namespace).Get(ctx, want.Metadata.Name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if err := validateStoredRequest(o, want); err != nil {
		return err
	}
	phase, _, err := unstructured.NestedString(o.Object, "status", "phase")
	if err != nil {
		return err
	}
	switch phase {
	case "", api.RestorePending, api.RestoreRestoring:
		return nil
	default:
		return errors.New("restore request is no longer awaiting recovery work")
	}
}

func validateStoredRequest(o *unstructured.Unstructured, want api.StoredRestore) error {
	got, err := api.ExportRestore(o)
	if err != nil {
		return err
	}
	if o.GetDeletionTimestamp() != nil || got.Metadata != want.Metadata || got.Spec != want.Spec {
		return errors.New("live Restore differs from the approved request")
	}
	return nil
}
