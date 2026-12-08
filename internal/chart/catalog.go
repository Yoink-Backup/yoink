package chart

import (
	"fmt"
	"maps"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// CatalogKinds are the kinds the chart renders the sections of its values' procedureCatalog as
// (templates/shared-*.yaml, templates/enrollment-policies.yaml), each section a map from name to spec.
var CatalogKinds = map[string]string{
	"sharedRuntimes": "ClusterBackupRuntime", "sharedProcedures": "ClusterBackupProcedure",
	"sharedTargetProfiles": "ClusterRecoveryTargetProfile", "sharedGrants": "ClusterBackupGrant",
	"sharedBindingFormats": "ClusterBindingFormat", "sharedRecoveryServices": "ClusterRecoveryService",
	"switchoverActions": "SwitchoverAction", "enrollmentPolicies": "BackupEnrollmentPolicy",
}

// Catalog are the objects of the chart's kinds that the procedureCatalog of values (a values file of the chart, or a
// recipe of it) declares, as `helm template` renders them: each with its name and spec alone, sorted by kind and name.
// Other keys of the values and of procedureCatalog are left out.
func Catalog(values []byte) ([]*unstructured.Unstructured, error) {
	var v struct {
		ProcedureCatalog map[string]any `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(values, &v); err != nil {
		return nil, err
	}
	var out []*unstructured.Unstructured
	for _, section := range slices.Sorted(maps.Keys(v.ProcedureCatalog)) {
		kind, ok := CatalogKinds[section]
		if !ok {
			continue
		}
		entries, ok := v.ProcedureCatalog[section].(map[string]any)
		if !ok && v.ProcedureCatalog[section] != nil {
			return nil, fmt.Errorf("procedureCatalog.%s is no map", section)
		}
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": kind, "spec": entries[name]}}
			obj.SetName(name)
			out = append(out, obj)
		}
	}
	return out, nil
}
