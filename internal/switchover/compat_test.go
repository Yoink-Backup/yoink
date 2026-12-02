package switchover

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/deploy"
)

// cluster is a fake API server that serves the given CRDs, each the program's own unless changed, with the version
// annotation of the release that applied them.
func cluster(t *testing.T, version string, change func(name string, crd map[string]any)) *dynamicfake.FakeDynamicClient {
	t.Helper()
	var objects []runtime.Object
	for _, name := range SwitchoverCRDs {
		raw, err := fs.ReadFile(deploy.CRDs, "backup.yoink-backup.org_"+strings.TrimSuffix(name, ".backup.yoink-backup.org")+".yaml")
		if err != nil {
			t.Fatal(err)
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(name, crd)
		}
		if len(crd) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{Object: crd}
		if version != "" {
			annotations := obj.GetAnnotations()
			annotations[VersionAnnotation] = version
			obj.SetAnnotations(annotations)
		}
		objects = append(objects, obj)
	}
	gvr := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "CustomResourceDefinitionList"}, objects...)
}

// A cluster whose CRDs are this program's is compatible. One whose CRD of a kind the switchover writes lacks a field
// of this program's, or requires one it does not, is refused with both releases named and what differs; its status
// differing is no matter, since the switchover writes no status. A cluster without the platform is no refusal until
// a step needs the platform there.
func TestASwitchoverRefusesAClusterOfAnIncompatibleRelease(t *testing.T) {
	ctx := context.Background()
	if ok, err := Compatible(ctx, cluster(t, "0.26.0", nil), deploy.CRDs, "0.26.0", true); !ok || err != nil {
		t.Fatalf("the same CRDs: %v %v", ok, err)
	}
	status := cluster(t, "0.26.1", func(name string, crd map[string]any) {
		if name == "restores.backup.yoink-backup.org" {
			props := dig(crd, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties", "status", "properties").(map[string]any)
			delete(props, "conditions")
		}
	})
	if ok, err := Compatible(ctx, status, deploy.CRDs, "0.26.0", true); !ok || err != nil {
		t.Fatalf("a status of another release: %v %v", ok, err)
	}
	older := cluster(t, "0.24.0", func(name string, crd map[string]any) {
		if name == "restores.backup.yoink-backup.org" {
			props := dig(crd, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties", "spec", "properties").(map[string]any)
			delete(props, "import")
		}
	})
	_, err := Compatible(ctx, older, deploy.CRDs, "0.26.0", true)
	for _, want := range []string{"Yoink! 0.24.0", "this yoink 0.26.0", "restores.backup.yoink-backup.org v1alpha2 .spec.import: removed"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("an older release: %v (want %q)", err, want)
		}
	}
	unnamed := cluster(t, "", func(name string, crd map[string]any) {
		if name == "switchovers.backup.yoink-backup.org" {
			spec := dig(crd, "spec", "versions", 0, "schema", "openAPIV3Schema", "properties", "spec").(map[string]any)
			spec["required"] = append(spec["required"].([]any), "approvedBy")
		}
	})
	if _, err := Compatible(ctx, unnamed, deploy.CRDs, "0.26.0", true); err == nil || !strings.Contains(err.Error(), "of an unknown release") || !strings.Contains(err.Error(), "newly requires approvedBy") {
		t.Fatalf("a release that requires more: %v", err)
	}
	bare := cluster(t, "", func(_ string, crd map[string]any) { clear(crd) })
	if ok, err := Compatible(ctx, bare, deploy.CRDs, "0.26.0", false); ok || err != nil {
		t.Fatalf("a cluster without the platform, not needed yet: %v %v", ok, err)
	}
	if _, err := Compatible(ctx, bare, deploy.CRDs, "0.26.0", true); err == nil || !strings.Contains(err.Error(), "serves no backups.backup.yoink-backup.org") {
		t.Fatalf("a cluster without the platform, needed: %v", err)
	}
}

func dig(o any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			o = o.(map[string]any)[k]
		case int:
			o = o.([]any)[k]
		}
	}
	return o
}
