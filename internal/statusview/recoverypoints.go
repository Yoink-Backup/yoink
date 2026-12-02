package statusview

import (
	"cmp"
	"context"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/archive"

	"k8s.io/client-go/dynamic"
)

// ReadRecoveryPoints lists the RecoveryPoints of a namespace ("" for every namespace) through the archive API, of one
// data set when dataSet names it, newest first and without their files. The client is the person's own: the API server
// lets the readers of a namespace's DataSets read its points.
func ReadRecoveryPoints(ctx context.Context, client dynamic.Interface, namespace, dataSet string) ([]archive.RecoveryPoint, error) {
	var selector string
	if dataSet != "" {
		selector = archive.LabelDataSet + "=" + dataSet
	}
	points, err := listTyped[archive.RecoveryPoint](ctx, client.Resource(archive.RecoveryPoints).Namespace(namespace), selector)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(points, func(a, b archive.RecoveryPoint) int {
		return cmp.Or(cmp.Compare(b.Spec.Run, a.Spec.Run), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Spec.DataSet.Name, b.Spec.DataSet.Name))
	})
	return points, nil
}

// ReadRecoveryPoint reads one RecoveryPoint (<data set>.<run>) with its file list, as ReadRecoveryPoints does.
func ReadRecoveryPoint(ctx context.Context, client dynamic.Interface, namespace, name string) (archive.RecoveryPoint, error) {
	return getTyped[archive.RecoveryPoint](ctx, client.Resource(archive.RecoveryPoints).Namespace(namespace), name)
}
