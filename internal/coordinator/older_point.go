package coordinator

import (
	"context"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// personsDrill reports whether a Restore is a restore test a person asked for: one that no tier rule scheduled and that
// is neither a change test nor a replacement check, which only the coordinator writes.
func personsDrill(restore *unstructured.Unstructured, spec restoreSpec) bool {
	_, scheduled, _ := unstructured.NestedMap(restore.Object, "spec", "schedule")
	_, replacement, _ := unstructured.NestedMap(restore.Object, "spec", "replacementCheck")
	return spec.Mode == api.ModeDrill && !scheduled && !replacement && spec.ChangeTest == nil
}

// olderPoint reports whether the point a restore test names was not the newest usable one of its data set at the
// request: for a Sealed data set the newest point its Backups had sealed by then, as the scheduler takes it, for an
// External one the newest point its status names. A point that cannot be shown to be the newest counts as older.
func (r *Runner) olderPoint(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, ds *unstructured.Unstructured, external bool) (bool, error) {
	var newest string
	if external {
		newest, _, _ = unstructured.NestedString(ds.Object, "status", "external", "newestPoint")
	} else {
		runs, err := r.Platform.Resource(Backups).Namespace(restore.GetNamespace()).List(ctx, metav1.ListOptions{})
		if err != nil {
			return false, fmt.Errorf("list Backups: %w", err)
		}
		asked := restore.GetCreationTimestamp().Time
		sealed := slices.DeleteFunc(runs.Items, func(b unstructured.Unstructured) bool {
			finished, _, _ := unstructured.NestedString(b.Object, "status", "finishedAt")
			at, err := time.Parse(time.RFC3339, finished)
			return err != nil || at.After(asked)
		})
		newest = api.NewestPoint(sealed, restore.GetNamespace(), spec.DataSetRef.Name)
	}
	return newest != spec.RecoveryPointRef.ID, nil
}
