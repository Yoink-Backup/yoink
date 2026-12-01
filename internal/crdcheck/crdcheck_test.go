package crdcheck

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"
)

// generated is the build's CRDs, as the chart ships them.
var generated = os.DirFS("../../deploy/charts/yoink/files/crds")

// served is the cluster's view of the generated CRDs, each changed by change when it names the CRD.
func served(t *testing.T, change map[string]func(map[string]any)) *dynfake.FakeDynamicClient {
	t.Helper()
	crds, err := load(generated)
	if err != nil {
		t.Fatal(err)
	}
	var objects []runtime.Object
	for _, crd := range crds {
		o := &unstructured.Unstructured{Object: crd}
		if f, ok := change[o.GetName()]; ok {
			if f == nil {
				continue
			}
			f(o.Object)
		}
		objects = append(objects, o)
	}
	s := runtime.NewScheme()
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(s, map[schema.GroupVersionResource]string{crdResource: "CustomResourceDefinitionList"}, objects...)
}

func version(o map[string]any) map[string]any {
	return o["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)
}

func TestTheGeneratedCRDsMatchThemselves(t *testing.T) {
	r, err := Check(t.Context(), served(t, nil), generated)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Missing) != 0 || len(r.Differing) != 0 {
		t.Fatalf("missing %v, differing %v", r.Missing, r.Differing)
	}
	crds, _ := load(generated)
	if len(crds) < 19 {
		t.Fatalf("read only %d generated CRDs", len(crds))
	}
}

// A CRD the cluster lacks, or a version of it that it does not serve, is missing: the build cannot work without it.
func TestAnAbsentKindOrUnservedVersionIsMissing(t *testing.T) {
	client := served(t, map[string]func(map[string]any){
		"backups.backup.yoink-backup.org":  nil,
		"restores.backup.yoink-backup.org": func(o map[string]any) { version(o)["served"] = false },
	})
	r, err := Check(t.Context(), client, generated)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"backups.backup.yoink-backup.org", "restores.backup.yoink-backup.org v1alpha2"}
	if !reflect.DeepEqual(r.Missing, want) {
		t.Fatalf("missing %v, want %v", r.Missing, want)
	}
	if len(r.Differing) != 0 {
		t.Fatalf("differing %v", r.Differing)
	}
}

// A served schema that differs from the build's, newer (an extra field) or older (a field less), is reported, never
// missing: version skew during a rollout is normal.
func TestASchemaOfAnotherBuildDiffers(t *testing.T) {
	client := served(t, map[string]func(map[string]any){
		"datasets.backup.yoink-backup.org": func(o map[string]any) {
			props := version(o)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)
			props["spec"].(map[string]any)["properties"].(map[string]any)["newer"] = map[string]any{"type": "string"}
		},
		"backuptiers.backup.yoink-backup.org": func(o map[string]any) {
			props := version(o)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)
			delete(props, "spec")
		},
	})
	r, err := Check(t.Context(), client, generated)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Missing) != 0 {
		t.Fatalf("missing %v", r.Missing)
	}
	want := []Difference{{CRD: "backuptiers.backup.yoink-backup.org", Version: "v1alpha2"}, {CRD: "datasets.backup.yoink-backup.org", Version: "v1alpha2"}}
	if !reflect.DeepEqual(r.Differing, want) {
		t.Fatalf("differing %v, want %v", r.Differing, want)
	}
}

// The API server returns integers as integers where the YAML file had them as numbers; that is no difference.
func TestNumbersCompareByValue(t *testing.T) {
	a := map[string]any{"maxLength": int64(253)}
	var b map[string]any
	if err := yaml.Unmarshal([]byte("maxLength: 253"), &b); err != nil {
		t.Fatal(err)
	}
	if !same(a, b) {
		t.Fatal("253 and 253.0 differ")
	}
}

// A binary built without its CRDs (the image's build once left out the file that embedded them) gets a nil set: Check
// and Bundle say so instead of panicking, and the coordinator stops at start with that message.
func TestABuildWithoutCRDsFailsWithAMessage(t *testing.T) {
	if _, err := Check(t.Context(), served(t, nil), nil); err == nil || !strings.Contains(err.Error(), "embeds no CRDs") {
		t.Fatalf("Check without CRDs: %v", err)
	}
	if _, err := Bundle(nil); err == nil || !strings.Contains(err.Error(), "embeds no CRDs") {
		t.Fatalf("Bundle without CRDs: %v", err)
	}
}

// Bundle writes every generated CRD, each its own document, as scripts/bundle_crds.py does for the publish run.
func TestBundleHoldsEveryGeneratedCRD(t *testing.T) {
	out, err := Bundle(generated)
	if err != nil {
		t.Fatal(err)
	}
	crds, _ := load(generated)
	if n := strings.Count(string(out), "kind: CustomResourceDefinition\n"); n != len(crds) {
		t.Fatalf("%d CRDs in the bundle, %d generated", n, len(crds))
	}
}
