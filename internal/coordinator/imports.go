package coordinator

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// ReconcileImports records on each ClusterBackupImport whether it serves: Ready True while it has not ended and ends at
// most a day after it was created, False once it ended (reason Expired) or when it would last longer (Invalid). The
// broker and the coordinator check the same before every read; the switchover that made the import removes it.
func (r *Runner) ReconcileImports(ctx context.Context) error {
	list, err := r.Platform.Resource(api.Imports).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var errs []error
	for i := range list.Items {
		obj := &list.Items[i]
		spec, created, err := api.ImportOf(obj)
		if err != nil {
			continue
		}
		var status struct {
			Conditions         []metav1.Condition `json:"conditions"`
			ObservedGeneration int64              `json:"observedGeneration"`
		}
		if err := api.Decode(obj.Object, &status, "status"); err != nil {
			errs = append(errs, err)
			continue
		}
		want := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Serving", Message: "serves its data sets until " + spec.Expires, ObservedGeneration: obj.GetGeneration()}
		switch err := spec.Usable(created, r.Now()); {
		case errors.Is(err, api.ErrImportExpired):
			want.Status, want.Reason, want.Message = metav1.ConditionFalse, "Expired", "expired "+spec.Expires+"; the broker serves no read through it"
		case err != nil:
			want.Status, want.Reason, want.Message = metav1.ConditionFalse, "Invalid", err.Error()
		}
		if c := meta.FindStatusCondition(status.Conditions, "Ready"); c != nil && c.Status == want.Status && c.Reason == want.Reason && c.Message == want.Message && status.ObservedGeneration == obj.GetGeneration() {
			continue
		}
		want.LastTransitionTime = metav1.NewTime(r.Now())
		meta.SetStatusCondition(&status.Conditions, want)
		conditions := make([]any, len(status.Conditions))
		for j, c := range status.Conditions {
			conditions[j] = map[string]any{"type": c.Type, "status": string(c.Status), "reason": c.Reason, "message": c.Message,
				"observedGeneration": c.ObservedGeneration, "lastTransitionTime": c.LastTransitionTime.UTC().Format("2006-01-02T15:04:05Z")}
		}
		obj.Object["status"] = map[string]any{"conditions": conditions, "observedGeneration": obj.GetGeneration()}
		if _, err := r.Platform.Resource(api.Imports).UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("import %s: %w", obj.GetName(), err))
		}
	}
	return errors.Join(errs...)
}
