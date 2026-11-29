// Package apitest holds fixtures of the platform's API for tests: a DataSet and the list kinds a fake dynamic client
// needs for the platform's resources.
package apitest

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// ListKinds are the platform's resources' list kinds, for dynamicfake.NewSimpleDynamicClientWithCustomListKinds.
var ListKinds = map[schema.GroupVersionResource]string{
	api.DataSets: "DataSetList",
	api.Restores: "RestoreList",
}

// DataSet is a DataSet with the given spec, as a consumer's chart renders it.
func DataSet(namespace, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/" + api.Version, "kind": "DataSet",
		"metadata": map[string]any{"name": name, "namespace": namespace, "generation": int64(1)},
		"spec":     spec,
	}}
}
