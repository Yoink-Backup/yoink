package crddocs

import (
	"strings"
	"testing"
)

const crd = `
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: things.example.test
spec:
  group: example.test
  names: {kind: Thing, plural: things, shortNames: [th]}
  scope: Cluster
  versions:
  - name: v1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        description: |-
          A Thing holds steps. It is an example.
        type: object
        required: [spec]
        properties:
          apiVersion: {type: string}
          kind: {type: string}
          metadata: {type: object}
          spec:
            type: object
            required: [steps]
            properties:
              steps:
                description: |-
                  The steps, each a <command> of a_b | c
                  in ` + "`a_<b>`" + `.
                type: array
                items:
                  type: object
                  properties:
                    mode: {type: string, enum: [Fast, Slow], default: Fast}
                    env:
                      type: object
                      additionalProperties: {type: string}
                    port: {x-kubernetes-int-or-string: true}
  - name: v0
    served: false
    storage: false
`

// TestAPageListsEveryFieldOfTheSchema: every field below a top-level part has its row, with the path a manifest's
// author writes, the type, and what is required, allowed and the default; the object's own fields have none.
func TestAPageListsEveryFieldOfTheSchema(t *testing.T) {
	kinds, err := Parse([]byte(crd))
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) != 1 || kinds[0].File() != "thing.v1.md" {
		t.Fatalf("the served version alone has a page: %+v", kinds)
	}
	page := kinds[0].Page()
	for _, want := range []string{
		"# Thing\n\n## Overview\n\nA Thing holds steps. It is an example.\n",
		"- API version: `example.test/v1`\n",
		"- Short names: `th`\n",
		"- Scope: the cluster\n",
		"\n## spec\n",
		"| `spec.steps` | list of object | The steps, each a &lt;command&gt; of a\\_b \\| c in `a_<b>`. Required. |",
		"| `spec.steps[].env` | map of string |  |",
		"| `spec.steps[].mode` | string | One of `Fast`, `Slow`. Default: `\"Fast\"`. |",
		"| `spec.steps[].port` | integer or string |  |",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q:\n%s", want, page)
		}
	}
	for _, not := range []string{"apiVersion", "## metadata", "## kind"} {
		if strings.Contains(strings.SplitN(page, "## spec", 2)[1], not) {
			t.Errorf("the page lists the object's own field %q", not)
		}
	}
}

// TestTheIndexListsTheKindsByName: one row per kind, linked to its page, with the first sentence of its description.
func TestTheIndexListsTheKindsByName(t *testing.T) {
	kinds, err := Parse([]byte(crd))
	if err != nil {
		t.Fatal(err)
	}
	index := Index(kinds)
	if want := "| [Thing](resources/thing.v1.md) | `example.test/v1` | Cluster | A Thing holds steps. |\n"; !strings.Contains(index, want) {
		t.Errorf("the index lacks %q:\n%s", want, index)
	}
}

// TestNoCRDIsRefused: what is no CRD, or serves no schema, is an error and no empty page.
func TestNoCRDIsRefused(t *testing.T) {
	if _, err := Parse([]byte("apiVersion: v1\nkind: ConfigMap\n")); err == nil {
		t.Error("a ConfigMap was taken for a CRD")
	}
}
