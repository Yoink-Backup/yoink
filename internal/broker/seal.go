package broker

import (
	"context"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// KubeSealable reads procedure registrations and capture runs from the API server (the broker's ClusterRole: get and
// list datasets and backups, get backuptiers).
type KubeSealable struct {
	Dyn dynamic.Interface
}

// Sealable resolves a registered procedure-bound DataSet that has a Backup which finished its capture.
func (k KubeSealable) Sealable(ctx context.Context, namespace, dataSet, backup string) error {
	ds, err := k.Dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if err != nil {
		return err
	}
	var spec struct {
		ProcedureRef struct {
			Name string `json:"name"`
		} `json:"procedureRef"`
	}
	var status struct {
		Enrollment struct {
			State string `json:"state"`
			Tier  string `json:"tier"`
		} `json:"enrollment"`
	}
	if err := api.Decode(ds.Object, &spec, "spec"); err != nil {
		return err
	}
	if err := api.Decode(ds.Object, &status, "status"); err != nil {
		return err
	}
	if ds.GetDeletionTimestamp() != nil || spec.ProcedureRef.Name == "" || status.Enrollment.State != "Registered" {
		return errors.New("no registered procedure-bound DataSet")
	}
	runs := []unstructured.Unstructured{}
	if backup != "" {
		b, err := k.Dyn.Resource(api.Backups).Namespace(namespace).Get(ctx, backup, metav1.GetOptions{})
		if err != nil {
			return err
		}
		runs = append(runs, *b)
	} else {
		list, err := k.Dyn.Resource(api.Backups).Namespace(namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		runs = list.Items
	}
	captured := false
	for _, b := range runs {
		var run struct {
			DataSetRef struct {
				Name string `json:"name"`
			} `json:"dataSetRef"`
		}
		var phase struct {
			Phase string `json:"phase"`
		}
		if api.Decode(b.Object, &run, "spec") == nil && api.Decode(b.Object, &phase, "status") == nil {
			captured = captured || (run.DataSetRef.Name == dataSet && phase.Phase == api.RunCaptured && b.GetDeletionTimestamp() == nil)
		}
	}
	if !captured {
		return fmt.Errorf("no Backup of %s/%s finished its capture", namespace, dataSet)
	}
	tier, err := k.Dyn.Resource(api.BackupTiers).Get(ctx, status.Enrollment.Tier, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("tier %s: %w", status.Enrollment.Tier, err)
	}
	var cadence struct {
		CaptureEvery string `json:"captureEvery"`
	}
	if err := api.Decode(tier.Object, &cadence, "spec"); err != nil {
		return err
	}
	_, err = api.ParseCadence(cadence.CaptureEvery)
	return err
}

// KubeFetchable reads procedure registrations and Restores from the API server (the broker's ClusterRole: get datasets,
// list restores).
type KubeFetchable struct {
	Dyn dynamic.Interface
}

// Fetchable resolves a registered procedure-bound DataSet with an unfinished Restore that asks for the point: by its
// recoveryPointRef, or, for an into, as the final point the coordinator recorded in its status.
func (k KubeFetchable) Fetchable(ctx context.Context, namespace, dataSet, point string) error {
	ds, err := k.Dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if err != nil {
		return err
	}
	var spec struct {
		ProcedureRef struct {
			Name string `json:"name"`
		} `json:"procedureRef"`
	}
	var status struct {
		Enrollment struct {
			State string `json:"state"`
		} `json:"enrollment"`
	}
	if api.Decode(ds.Object, &spec, "spec") != nil || api.Decode(ds.Object, &status, "status") != nil ||
		ds.GetDeletionTimestamp() != nil || spec.ProcedureRef.Name == "" || status.Enrollment.State != "Registered" {
		return errors.New("no registered procedure-bound DataSet")
	}
	restores := api.DataSets.GroupVersion().WithResource("restores")
	list, err := k.Dyn.Resource(restores).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, r := range list.Items {
		var rs api.RestoreSpec
		var st api.RestoreStatus
		if api.Decode(r.Object, &rs, "spec") != nil || api.Decode(r.Object, &st, "status") != nil || r.GetDeletionTimestamp() != nil {
			continue
		}
		open := !api.RestoreFinished(st.Phase)
		// an into names no point: it restores the final one the coordinator took and recorded in its status
		asked := rs.RecoveryPointRef != nil && rs.RecoveryPointRef.ID == point || rs.Mode == api.ModeInto && rs.RecoveryPointRef == nil && st.FinalPoint == point
		if open && rs.DataSetRef != nil && rs.DataSetRef.Name == dataSet && asked {
			return nil
		}
	}
	return fmt.Errorf("no unfinished Restore of %s/%s asks for %s", namespace, dataSet, point)
}
