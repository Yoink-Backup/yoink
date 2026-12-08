// Package recipe reads the chart's recipes (deploy/charts/yoink/recipes/<name>.yaml), for the recipes' own tests: the
// objects a recipe's entries render as (Objects), written as a file of declarations (Manifests) for the tests that
// load, replay or switch over with them, and one entry's spec (Spec).
package recipe

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/chart"
)

// Path is the file of the chart's recipe name.
func Path(name string) string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "deploy", "charts", "yoink", "recipes", name+".yaml")
}

// Objects are the objects the entries of the named recipes render as, in the order of names.
func Objects(t testing.TB, names ...string) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	for _, name := range names {
		raw, err := os.ReadFile(Path(name))
		if err != nil {
			t.Fatal(err)
		}
		objs, err := chart.Catalog(raw)
		if err != nil {
			t.Fatalf("recipe %s: %v", name, err)
		}
		out = append(out, objs...)
	}
	return out
}

// Manifests writes the objects of the named recipes into dir as one file of declarations, as kubectl and
// `yoink --offline` take them, and returns its path.
func Manifests(t testing.TB, dir string, names ...string) string {
	t.Helper()
	var docs []string
	for _, o := range Objects(t, names...) {
		raw, err := yaml.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, string(raw))
	}
	path := filepath.Join(dir, strings.Join(names, "+")+".yaml")
	if err := os.WriteFile(path, []byte(strings.Join(docs, "---\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Spec is the spec of the recipe name's entry of kind and entry name.
func Spec(t testing.TB, name, kind, entry string) map[string]any {
	t.Helper()
	for _, o := range Objects(t, name) {
		if o.GetKind() == kind && o.GetName() == entry {
			spec, _ := o.Object["spec"].(map[string]any)
			return spec
		}
	}
	t.Fatalf("the recipe %s declares no %s %s", name, kind, entry)
	return nil
}
