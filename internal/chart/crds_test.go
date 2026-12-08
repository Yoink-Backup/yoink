package chart

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// generatedCRDs are the CRDs controller-gen made of internal/api/v1alpha2, by name.
func generatedCRDs(t *testing.T) map[string]object {
	t.Helper()
	files, _ := filepath.Glob(chartDir + "/files/crds/*.yaml")
	crds := map[string]object{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var o object
		if err := yaml.Unmarshal(raw, &o); err != nil {
			t.Fatal(err)
		}
		crds[dig(o, "metadata", "name").(string)] = o
	}
	if len(crds) == 0 {
		t.Fatal("no generated CRD")
	}
	return crds
}

func renderedCRDs(objects []object) map[string]object {
	crds := map[string]object{}
	for _, o := range objects {
		if o["kind"] == "CustomResourceDefinition" {
			crds[dig(o, "metadata", "name").(string)] = o
		}
	}
	return crds
}

// asJSON is o as plain JSON values, without its annotations.
func asJSON(t *testing.T, o object) any {
	t.Helper()
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	delete(v["metadata"].(map[string]any), "annotations")
	return v
}

// TestTheChartShipsTheGeneratedCRDsUnchanged: the chart renders every generated CRD and nothing else as a CRD, each as
// generated but for the annotations it adds: kept on uninstall, applied first and never pruned by Argo CD.
func TestTheChartShipsTheGeneratedCRDsUnchanged(t *testing.T) {
	generated := generatedCRDs(t)
	rendered := renderedCRDs(render(t))
	if len(rendered) != len(generated) {
		t.Fatalf("the chart renders %d CRDs, %d are generated", len(rendered), len(generated))
	}
	for name, g := range generated {
		r, ok := rendered[name]
		if !ok {
			t.Errorf("the chart does not render %s", name)
			continue
		}
		if !reflect.DeepEqual(asJSON(t, g), asJSON(t, r)) {
			t.Errorf("the chart changes %s", name)
		}
		annotations, _ := dig(r, "metadata", "annotations").(map[string]any)
		for k, v := range map[string]string{
			"helm.sh/resource-policy":               "keep",
			"argocd.argoproj.io/sync-options":       "Prune=false",
			"argocd.argoproj.io/sync-wave":          "-1",
			"controller-gen.kubebuilder.io/version": dig(g, "metadata", "annotations", "controller-gen.kubebuilder.io/version").(string),
			// the release whose chart applied it, which a switchover checks its own against
			"backup.yoink-backup.org/version": "0.0.0",
		} {
			if annotations[k] != v {
				t.Errorf("%s: annotation %s is %v, want %s", name, k, annotations[k], v)
			}
		}
	}
}

// TestTheCRDsCanBeLeftToAnotherInstaller: crds.install off renders none; crds.keep off lets an uninstall take them.
func TestTheCRDsCanBeLeftToAnotherInstaller(t *testing.T) {
	if n := len(renderedCRDs(render(t, "crds.install=false"))); n != 0 {
		t.Errorf("crds.install=false renders %d CRDs", n)
	}
	for name, crd := range renderedCRDs(render(t, "crds.keep=false", "crds.annotations=null")) {
		if a := dig(crd, "metadata", "annotations", "helm.sh/resource-policy"); a != nil {
			t.Errorf("%s keeps its resource policy %v", name, a)
		}
		if a := dig(crd, "metadata", "annotations", "argocd.argoproj.io/sync-wave"); a != nil {
			t.Errorf("%s keeps its sync wave %v", name, a)
		}
	}
}

// TestEveryPrintedColumnReadsAField: each additional printer column of a generated CRD reads a field its schema
// declares, so no column of kubectl get stays empty after a field is removed.
func TestEveryPrintedColumnReadsAField(t *testing.T) {
	for name, crd := range generatedCRDs(t) {
		versions, _ := dig(crd, "spec", "versions").([]any)
		for _, v := range versions {
			version, _ := v.(map[string]any)
			schema, _ := dig(version, "schema", "openAPIV3Schema").(map[string]any)
			columns, _ := version["additionalPrinterColumns"].([]any)
			for _, c := range columns {
				column, _ := c.(map[string]any)
				path, _ := column["jsonPath"].(string)
				if !schemaHas(schema, path) {
					t.Errorf("%s: the column %v reads %s, which the schema does not declare", name, column["name"], path)
				}
			}
		}
	}
}

var filters = regexp.MustCompile(`\[[^]]*\]`)

// schemaHas reports whether the JSONPath's fields (.a.b, .a[?(...)].b) are declared in the schema, or lie below an
// object of any keys.
func schemaHas(schema map[string]any, path string) bool {
	for _, field := range strings.Split(strings.TrimPrefix(filters.ReplaceAllString(path, "[]"), "."), ".") {
		filtered := strings.Contains(field, "[")
		field, _, _ = strings.Cut(field, "[")
		if properties, ok := schema["properties"].(map[string]any); ok {
			next, ok := properties[field].(map[string]any)
			if !ok {
				return false
			}
			schema = next
		} else if field != "metadata" && schema["x-kubernetes-preserve-unknown-fields"] != true {
			return false
		}
		if filtered {
			items, _ := schema["items"].(map[string]any)
			schema = items
		}
		if field == "metadata" && schema["properties"] == nil {
			return true
		}
	}
	return true
}

// TestEveryPropertyIsDescribed: every property of every generated CRD, below lists and maps too, has a description
// (a Go doc comment on its field or type), so the resources' reference leaves none unexplained.
func TestEveryPropertyIsDescribed(t *testing.T) {
	for name, crd := range generatedCRDs(t) {
		versions, _ := dig(crd, "spec", "versions").([]any)
		for _, v := range versions {
			schema, _ := dig(v.(map[string]any), "schema", "openAPIV3Schema").(map[string]any)
			for _, path := range undescribed(schema, "") {
				t.Errorf("%s: %s has no description", name, path)
			}
		}
	}
}

// undescribed are the paths below schema whose property has no description, but the kind's own apiVersion, kind
// and metadata.
func undescribed(schema map[string]any, path string) []string {
	var out []string
	if properties, ok := schema["properties"].(map[string]any); ok {
		for key, p := range properties {
			property, _ := p.(map[string]any)
			if path == "" && (key == "apiVersion" || key == "kind" || key == "metadata") {
				continue
			}
			if d, _ := property["description"].(string); d == "" {
				out = append(out, path+"."+key)
			}
			out = append(out, undescribed(property, path+"."+key)...)
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		out = append(out, undescribed(items, path+"[]")...)
	}
	if values, ok := schema["additionalProperties"].(map[string]any); ok {
		out = append(out, undescribed(values, path+"{}")...)
	}
	return out
}
