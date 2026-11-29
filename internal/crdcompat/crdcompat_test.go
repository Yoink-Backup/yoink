package crdcompat

import (
	"slices"
	"strings"
	"testing"
)

// crd is a CRD of one version whose spec takes the given properties (YAML, indented under properties:).
func crd(version, spec string) []byte {
	return []byte(`apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: procedures.example.com
spec:
  group: example.com
  versions:
  - name: ` + version + `
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
` + spec)
}

const base = `            properties:
              beside: {type: string, enum: [allowed, refused]}
              mode: {type: string, enum: [drill, beside]}
              steps:
                type: array
                items:
                  type: object
                  properties:
                    exec: {type: array, items: {type: string}}
              labels: {type: object, additionalProperties: {type: string}}
`

func breaking(t *testing.T, head []byte, allowed string) []string {
	t.Helper()
	allow, err := ParseAllowed(allowed)
	if err != nil {
		t.Fatal(err)
	}
	found, err := Breaking(map[string][]byte{"procedures.yaml": crd("v1alpha2", base)}, map[string][]byte{"procedures.yaml": head}, allow)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// The break that stopped every cluster's sync: a procedure's beside went from a string to an object, which the live
// objects of the old schema no longer fit.
func TestAFieldThatChangesItsTypeIsBreaking(t *testing.T) {
	head := crd("v1alpha2", strings.Replace(base, "beside: {type: string, enum: [allowed, refused]}", "beside: {type: object, properties: {store: {type: object}}}", 1))
	if got := breaking(t, head, ""); !slices.Equal(got, []string{"procedures.example.com v1alpha2 .spec.beside: type string becomes object"}) {
		t.Fatalf("%q", got)
	}
}

func TestARemovedFieldANarrowedEnumAndANewRequiredFieldAreBreaking(t *testing.T) {
	spec := strings.NewReplacer(
		"              labels: {type: object, additionalProperties: {type: string}}\n", "",
		"enum: [drill, beside]", "enum: [drill]",
		"exec: {type: array, items: {type: string}}", "exec: {type: array, items: {type: integer}}",
	).Replace(base) + "            required: [mode]\n"
	want := []string{
		"procedures.example.com v1alpha2 .spec.labels: removed",
		"procedures.example.com v1alpha2 .spec.mode: no longer takes beside",
		"procedures.example.com v1alpha2 .spec.steps[].exec[]: type string becomes integer",
		"procedures.example.com v1alpha2 .spec: newly requires mode",
	}
	if got := breaking(t, crd("v1alpha2", spec), ""); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}

func TestNewFieldsWiderEnumsAndNewVersionsAreCompatible(t *testing.T) {
	spec := strings.Replace(base, "enum: [drill, beside]", "enum: [drill, beside, into]", 1) + "              sample: {type: object}\n"
	if got := breaking(t, crd("v1alpha2", spec), ""); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	// a new version is the API's own way to change a field: the old version keeps its schema
	if got := breaking(t, crd("v1alpha3", "            properties:\n              beside: {type: object}\n"), ""); len(got) != 0 {
		t.Fatalf("%q", got)
	}
}

func TestAnExplicitMigrationLetsABreakingChangePass(t *testing.T) {
	head := crd("v1alpha2", strings.Replace(base, "beside: {type: string, enum: [allowed, refused]}", "beside: {type: object}", 1))
	allowed := "# migrations\nprocedures.example.com v1alpha2 .spec.beside  the deployment replaces the procedures whole\n"
	if got := breaking(t, head, allowed); len(got) != 0 {
		t.Fatalf("%q", got)
	}
	if _, err := ParseAllowed("procedures.example.com v1alpha2 .spec.beside\n"); err == nil {
		t.Fatal("an allowance without its migration passed")
	}
}

// A node that preserves unknown fields takes any children, but not a value of another type.
func TestAFieldThatBecomesAFreeFormObjectIsBreaking(t *testing.T) {
	head := crd("v1alpha2", strings.Replace(base, "beside: {type: string, enum: [allowed, refused]}", "beside: {type: object, x-kubernetes-preserve-unknown-fields: true}", 1))
	if got := breaking(t, head, ""); !slices.Equal(got, []string{"procedures.example.com v1alpha2 .spec.beside: type string becomes object"}) {
		t.Fatalf("%q", got)
	}
}
