package recipe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// definition is a generated CRD's schema and rules, compiled as the API server compiles them.
type definition struct {
	schema validation.SchemaValidator
	rules  *cel.Validator
	tree   *schema.Structural
}

var (
	definitionsMu sync.Mutex
	definitions   = map[string]*definition{}
)

// crds is the chart's directory of generated CRDs, found from the test's directory up to the module's root.
func crds(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "deploy", "charts", "yoink", "files", "crds")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's directory")
		}
		dir = parent
	}
}

func compiled(t testing.TB, kind string) *definition {
	t.Helper()
	definitionsMu.Lock()
	defer definitionsMu.Unlock()
	if d, ok := definitions[kind]; ok {
		return d
	}
	plural := strings.ToLower(kind) + "s"
	if strings.HasSuffix(plural, "ys") {
		plural = strings.TrimSuffix(plural, "ys") + "ies"
	}
	raw, err := os.ReadFile(filepath.Join(crds(t), "backup.yoink-backup.org_"+plural+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	v, _, err := validation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	d := &definition{schema: v, rules: cel.NewValidator(tree, true, celconfig.PerCallLimit), tree: tree}
	definitions[kind] = d
	return d
}

// Admitted fails the test unless the object (JSON) is valid under its kind's generated CRD: its schema and its rules,
// as the API server admits it.
func Admitted(t testing.TB, kind string, data []byte) {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	d := compiled(t, kind)
	errs := validation.ValidateCustomResource(field.NewPath(""), obj, d.schema)
	if d.rules != nil {
		more, _ := d.rules.Validate(context.Background(), field.NewPath(""), d.tree, obj, nil, celconfig.RuntimeCELCostBudget)
		errs = append(errs, more...)
	}
	if len(errs) > 0 {
		name, _ := obj["metadata"].(map[string]any)["name"].(string)
		t.Fatalf("%s %s is not valid under its CRD: %v", kind, name, errs.ToAggregate())
	}
}
