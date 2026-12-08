package chart

import "testing"

// TestCatalogReadsTheSectionsAsTheChartRendersThem: each entry of a section of procedureCatalog is an object of the
// section's kind with its name and spec, sorted; other keys are left out.
func TestCatalogReadsTheSectionsAsTheChartRendersThem(t *testing.T) {
	objs, err := Catalog([]byte(`requires: [other]
procedureCatalog:
  tierAnnotation: x
  switchoverActions: {b: {description: b}, a: {description: a}}
  sharedRuntimes: {r: {image: {digest: d}}}
`))
	if err != nil || len(objs) != 3 {
		t.Fatalf("%v %v", objs, err)
	}
	if objs[0].GetKind() != "ClusterBackupRuntime" || objs[0].GetName() != "r" || objs[1].GetName() != "a" || objs[2].GetKind() != "SwitchoverAction" ||
		objs[1].GetAPIVersion() != "backup.yoink-backup.org/v1alpha2" || objs[2].Object["spec"].(map[string]any)["description"] != "b" {
		t.Fatalf("%v", objs)
	}
	if _, err := Catalog([]byte("procedureCatalog: {sharedRuntimes: [a]}")); err == nil {
		t.Fatal("a section that is no map was read")
	}
}
