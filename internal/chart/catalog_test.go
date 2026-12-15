package chart

import "testing"

// TestCatalogReadsTheSectionsAsTheChartRendersThem: each entry of a section of procedureCatalog is an object of the
// section's kind with its name and spec, sorted; other keys are left out.
func TestCatalogReadsTheSectionsAsTheChartRendersThem(t *testing.T) {
	objs, err := Catalog([]byte(`requires: [other]
procedureCatalog:
  tierAnnotation: x
  sharedGrants: {b: {description: b}, a: {description: a}}
  sharedRuntimes: {r: {image: {digest: d}}}
`))
	if err != nil || len(objs) != 3 {
		t.Fatalf("%v %v", objs, err)
	}
	if objs[0].GetKind() != "ClusterBackupGrant" || objs[0].GetName() != "a" || objs[1].GetName() != "b" || objs[2].GetKind() != "ClusterBackupRuntime" ||
		objs[0].GetAPIVersion() != "backup.yoink-backup.org/v1alpha2" || objs[1].Object["spec"].(map[string]any)["description"] != "b" {
		t.Fatalf("%v", objs)
	}
	if _, err := Catalog([]byte("procedureCatalog: {sharedRuntimes: [a]}")); err == nil {
		t.Fatal("a section that is no map was read")
	}
}
