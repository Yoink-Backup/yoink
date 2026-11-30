package coordinator

import (
	"context"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// replacedProcedure is the catalog a point's restore runs from: procedure.ReplaceProcedure with the cluster's live
// declarations.
func (r *Runner) replacedProcedure(ctx context.Context, c enrollment.CaptureCatalog, catalog []byte, run string) (enrollment.CaptureCatalog, []byte, *api.StepProcedure, error) {
	return procedure.ReplaceProcedure(ctx, c, catalog, run, r.liveDeclaration)
}

// runtimeReplacements are the live runtimes that declare one of the catalog's frozen runtime images replaced
// (procedure.RuntimeReplacements with the cluster's live declarations).
func (r *Runner) runtimeReplacements(ctx context.Context, c enrollment.CaptureCatalog) (map[procedure.ReplacementKey]procedure.Replacement, error) {
	return procedure.RuntimeReplacements(ctx, c, r.liveDeclaration)
}

// declarationResources are the resources of the declaration kinds a restore reads as they are now.
var declarationResources = map[string]schema.GroupVersionResource{
	"ClusterBackupProcedure": api.DataSets.GroupVersion().WithResource("clusterbackupprocedures"),
	"BackupProcedure":        api.DataSets.GroupVersion().WithResource("backupprocedures"),
	"ClusterBackupRuntime":   Runtimes,
	"BackupRuntime":          NamespacedRuntimes,
}

// liveDeclaration is the cluster's declaration of a kind, namespace and name (procedure.Declarations): nil when there is
// none.
func (r *Runner) liveDeclaration(ctx context.Context, kind, namespace, name string) (*unstructured.Unstructured, error) {
	gvr, ok := declarationResources[kind]
	if !ok {
		return nil, fmt.Errorf("no declaration kind %q", kind)
	}
	var obj *unstructured.Unstructured
	var err error
	if namespace == "" {
		obj, err = r.Platform.Resource(gvr).Get(ctx, name, metav1.GetOptions{})
	} else {
		obj, err = r.Platform.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}
