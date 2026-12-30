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

// Sealable resolves a registered procedure-bound DataSet that has a Backup which is capturing or finished its capture:
// a capture's stream server stores the artifacts while the steps write them.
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
			captured = captured || (run.DataSetRef.Name == dataSet && (phase.Phase == api.RunRunning || phase.Phase == api.RunCaptured) && b.GetDeletionTimestamp() == nil)
		}
	}
	if !captured {
		return fmt.Errorf("no Backup of %s/%s is capturing or finished its capture", namespace, dataSet)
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
// recoveryPointRef, for an into as the final point the coordinator recorded in its status, or for an into from another
// cluster's backups as its import's point, which the import's repositories serve (Source). The Restore's schedule must
// name site, or none for an empty one: a schedule is the scheduler's alone and never changes, so a restore test gets no
// other copy than the one its tier rule names, and nobody else a copy at another site.
func (k KubeFetchable) Fetchable(ctx context.Context, namespace, dataSet, point, site string) (Source, error) {
	ds, err := k.Dyn.Resource(api.DataSets).Namespace(namespace).Get(ctx, dataSet, metav1.GetOptions{})
	if err != nil {
		return Source{}, err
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
		return Source{}, errors.New("no registered procedure-bound DataSet")
	}
	restores := api.DataSets.GroupVersion().WithResource("restores")
	list, err := k.Dyn.Resource(restores).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return Source{}, err
	}
	for _, r := range list.Items {
		var rs api.RestoreSpec
		var st api.RestoreStatus
		if api.Decode(r.Object, &rs, "spec") != nil || api.Decode(r.Object, &st, "status") != nil || r.GetDeletionTimestamp() != nil {
			continue
		}
		if api.RestoreFinished(st.Phase) || rs.DataSetRef == nil || rs.DataSetRef.Name != dataSet {
			continue
		}
		if named := rs.Schedule; (named == nil && site != "") || (named != nil && named.Site != site) {
			continue
		}
		if rs.Import != nil {
			// an into from another cluster's backups restores its import's point, never one of this cluster
			if rs.Mode == api.ModeInto && rs.Import.Point == point {
				return Source{Import: rs.Import.Name, DataSet: rs.Import.DataSet, To: namespace + "/" + dataSet}, nil
			}
			continue
		}
		// an into names no point: it restores the final one the coordinator took and recorded in its status
		if rs.RecoveryPointRef != nil && rs.RecoveryPointRef.ID == point || rs.Mode == api.ModeInto && rs.RecoveryPointRef == nil && st.FinalPoint == point {
			return Source{}, nil
		}
	}
	return Source{}, fmt.Errorf("no unfinished Restore of %s/%s asks for %s", namespace, dataSet, point)
}
