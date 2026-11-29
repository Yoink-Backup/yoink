package statusview

import (
	"cmp"
	"context"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/archive"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

// ReadRecoveryPoints lists the RecoveryPoints of a namespace ("" for every namespace) through the archive API, of one
// data set when dataSet names it, newest first and without their files. The client is the person's own: the API server
// lets the readers of a namespace's DataSets read its points.
func ReadRecoveryPoints(ctx context.Context, client dynamic.Interface, namespace, dataSet string) ([]archive.RecoveryPoint, error) {
	options := metav1.ListOptions{}
	if dataSet != "" {
		options.LabelSelector = archive.LabelDataSet + "=" + dataSet
	}
	list, err := client.Resource(archive.RecoveryPoints).Namespace(namespace).List(ctx, options)
	if err != nil {
		return nil, err
	}
	points := make([]archive.RecoveryPoint, len(list.Items))
	for i, item := range list.Items {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &points[i]); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(points, func(a, b archive.RecoveryPoint) int {
		return cmp.Or(cmp.Compare(b.Spec.Run, a.Spec.Run), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Spec.DataSet.Name, b.Spec.DataSet.Name))
	})
	return points, nil
}

// ReadRecoveryPoint reads one RecoveryPoint (<data set>.<run>) with its file list, as ReadRecoveryPoints does.
func ReadRecoveryPoint(ctx context.Context, client dynamic.Interface, namespace, name string) (archive.RecoveryPoint, error) {
	var point archive.RecoveryPoint
	o, err := client.Resource(archive.RecoveryPoints).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return point, err
	}
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &point)
	return point, err
}
