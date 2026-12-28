package archiveserver

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// retrySeconds is when a client is to ask again for a list still being read.
const retrySeconds = 5

// RecoveryPointREST serves RecoveryPoints from the cluster's repositories: get and list only. The points are the
// repositories' and never change through the API, so there is no create, update, delete or watch. The API server's
// delegated authorization has decided each request before it arrives here.
type RecoveryPointREST struct {
	Points *archive.Points
}

func (r *RecoveryPointREST) resource() schema.GroupResource {
	return archive.RecoveryPoints.GroupResource()
}

// New is an empty archive.RecoveryPoint.
func (r *RecoveryPointREST) New() runtime.Object { return &archive.RecoveryPoint{} }

// NewList is an empty list of RecoveryPoints.
func (r *RecoveryPointREST) NewList() runtime.Object { return &archive.RecoveryPointList{} }

// Destroy releases nothing: the points hold no connection.
func (r *RecoveryPointREST) Destroy() {}

// NamespaceScoped says RecoveryPoints belong to a namespace.
func (r *RecoveryPointREST) NamespaceScoped() bool { return true }

// GetSingularName names one archive.RecoveryPoint.
func (r *RecoveryPointREST) GetSingularName() string { return "recoverypoint" }

// Get reads one archive.RecoveryPoint with its files, fresh from the repositories.
func (r *RecoveryPointREST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	point, err := r.Points.Get(ctx, ns, name)
	if errors.Is(err, archive.ErrPointNotFound) {
		return nil, apierrors.NewNotFound(r.resource(), name)
	}
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	return point, nil
}

// List reads the RecoveryPoints of the request's namespace, or of every namespace, that the label selector matches,
// without their files.
func (r *RecoveryPointREST) List(ctx context.Context, options *metainternalversion.ListOptions) (runtime.Object, error) {
	ns, _ := genericapirequest.NamespaceFrom(ctx)
	points, err := r.Points.List(ctx, ns)
	if err != nil {
		if errors.Is(err, archive.ErrStillReading) {
			return nil, apierrors.NewTooManyRequests(err.Error(), retrySeconds)
		}
		return nil, apierrors.NewInternalError(err)
	}
	selector := labels.Everything()
	if options != nil && options.LabelSelector != nil {
		selector = options.LabelSelector
	}
	list := &archive.RecoveryPointList{TypeMeta: metav1.TypeMeta{APIVersion: archive.GroupVersion.String(), Kind: "RecoveryPointList"}}
	for _, p := range points {
		if selector.Matches(labels.Set(p.Labels)) {
			list.Items = append(list.Items, p)
		}
	}
	return list, nil
}

// ConvertToTable is what kubectl get shows of RecoveryPoints: Copies counts the visible copies of the repositories.
func (r *RecoveryPointREST) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	table := &metav1.Table{ColumnDefinitions: []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name"},
		{Name: "Data Set", Type: "string"},
		{Name: "Exists", Type: "boolean", Description: "a DataSet of that name exists now"},
		{Name: "Run", Type: "string"},
		{Name: "Data", Type: "string", Description: "the point's data bytes as captured: its files'"},
		{Name: "Index", Type: "string", Description: "the point archive's plaintext bytes: its catalog, indexes and evidence"},
		{Name: "Copies", Type: "string", Description: "visible copies of the repositories"},
		{Name: "Age", Type: "date"},
	}}
	var points []archive.RecoveryPoint
	switch o := object.(type) {
	case *archive.RecoveryPoint:
		points = []archive.RecoveryPoint{*o}
	case *archive.RecoveryPointList:
		points = o.Items
		table.ResourceVersion, table.Continue = o.ResourceVersion, o.Continue
	default:
		return nil, fmt.Errorf("no table of %T", object)
	}
	for i := range points {
		p := &points[i]
		visible := 0
		for _, c := range p.Spec.Copies {
			if c.State == repository.CopyVisible {
				visible++
			}
		}
		table.Rows = append(table.Rows, metav1.TableRow{
			Cells: []any{p.Name, p.Spec.DataSet.Name, p.Spec.DataSet.Exists, p.Spec.Run, api.ByteSize(p.Spec.DataBytes), api.ByteSize(p.Spec.Size),
				fmt.Sprintf("%d/%d", visible, len(r.Points.Repositories)), p.CreationTimestamp.Time},
			Object: runtime.RawExtension{Object: p},
		})
	}
	return table, nil
}
