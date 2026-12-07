// Package crddocs renders the generated CRDs (deploy/charts/yoink/files/crds) as the Markdown pages of docs/resources:
// one page per kind with every field of its schema, its type and its description, and an index of the kinds. The
// pages are generated like the CRDs themselves (go generate ./internal/api/v1alpha2), from nothing but the CRDs, so
// every kind is documented the same way and none by hand.
package crddocs

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// Kind is one served version of one CRD.
type Kind struct {
	// Name is the kind, such as BackupProcedure.
	Name string
	// Group, Version, Plural and Scope are the CRD's.
	Group, Version, Plural, Scope string
	// ShortNames are the names kubectl also takes.
	ShortNames []string
	// Schema is the version's schema.
	Schema *apiextensionsv1.JSONSchemaProps
}

// Parse reads one CRD and returns its served versions, in the CRD's order.
func Parse(raw []byte) ([]Kind, error) {
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(raw, &crd); err != nil {
		return nil, err
	}
	if crd.Kind != "CustomResourceDefinition" {
		return nil, fmt.Errorf("a %q is no CustomResourceDefinition", crd.Kind)
	}
	var kinds []Kind
	for _, v := range crd.Spec.Versions {
		if !v.Served || v.Schema == nil || v.Schema.OpenAPIV3Schema == nil {
			continue
		}
		kinds = append(kinds, Kind{
			Name: crd.Spec.Names.Kind, Group: crd.Spec.Group, Version: v.Name, Plural: crd.Spec.Names.Plural,
			Scope: string(crd.Spec.Scope), ShortNames: crd.Spec.Names.ShortNames, Schema: v.Schema.OpenAPIV3Schema,
		})
	}
	if len(kinds) == 0 {
		return nil, fmt.Errorf("the CRD %s serves no version with a schema", crd.Name)
	}
	return kinds, nil
}

// File is the name of the kind's page below docs/resources.
func (k Kind) File() string {
	return strings.ToLower(k.Name) + "." + k.Version + ".md"
}

const generated = "<!-- Generated from deploy/charts/yoink/files/crds by go generate ./internal/api/v1alpha2; do not edit. -->\n\n"

// Page renders the kind's page: its names, and one table of fields for each top-level part of its schema.
func (k Kind) Page() string {
	var b strings.Builder
	b.WriteString(generated)
	fmt.Fprintf(&b, "# %s\n\n## Overview\n\n", k.Name)
	if d := text(k.Schema.Description); d != "" {
		b.WriteString(d + "\n\n")
	}
	fmt.Fprintf(&b, "- API version: `%s/%s`\n- Kind: `%s`\n- Plural: `%s`\n", k.Group, k.Version, k.Name, k.Plural)
	if len(k.ShortNames) > 0 {
		fmt.Fprintf(&b, "- Short names: `%s`\n", strings.Join(k.ShortNames, "`, `"))
	}
	scope := "one namespace"
	if k.Scope == string(apiextensionsv1.ClusterScoped) {
		scope = "the cluster"
	}
	fmt.Fprintf(&b, "- Scope: %s\n\n", scope)
	b.WriteString("This page lists every field of the kind's schema. The [concepts](../concepts.md) explain how the kinds fit\ntogether, and the [resources](../resources.md) page lists them all.\n")
	for _, name := range sorted(k.Schema.Properties) {
		if name == "apiVersion" || name == "kind" || name == "metadata" {
			continue
		}
		part := k.Schema.Properties[name]
		fmt.Fprintf(&b, "\n## %s\n\n", name)
		if d := text(part.Description); d != "" {
			b.WriteString(d + "\n\n")
		}
		var rows []string
		fields(&rows, name, &part, slices.Contains(k.Schema.Required, name))
		if len(rows) > 1 {
			b.WriteString("| Field | Type | Description |\n| --- | --- | --- |\n")
			b.WriteString(strings.Join(rows[1:], ""))
		}
	}
	return b.String()
}

// fields appends the row of the field at path and the rows of every field below it.
func fields(rows *[]string, path string, s *apiextensionsv1.JSONSchemaProps, required bool) {
	notes := []string{text(s.Description)}
	if required {
		notes = append(notes, "Required.")
	}
	if len(s.Enum) > 0 {
		values := make([]string, len(s.Enum))
		for i, e := range s.Enum {
			values[i] = "`" + strings.Trim(string(e.Raw), `"`) + "`"
		}
		notes = append(notes, "One of "+strings.Join(values, ", ")+".")
	}
	if s.Default != nil {
		notes = append(notes, "Default: `"+strings.ReplaceAll(string(s.Default.Raw), "|", `\|`)+"`.")
	}
	*rows = append(*rows, fmt.Sprintf("| `%s` | %s | %s |\n", path, typeOf(s), strings.TrimSpace(strings.Join(notes, " "))))
	for s.Type == "array" && s.Items != nil && s.Items.Schema != nil {
		path, s = path+"[]", s.Items.Schema
	}
	if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
		path, s = path+".*", s.AdditionalProperties.Schema
		for s.Type == "array" && s.Items != nil && s.Items.Schema != nil {
			path, s = path+"[]", s.Items.Schema
		}
	}
	for _, name := range sorted(s.Properties) {
		child := s.Properties[name]
		fields(rows, path+"."+name, &child, slices.Contains(s.Required, name))
	}
}

// typeOf names a schema's type the way a manifest's author reads it.
func typeOf(s *apiextensionsv1.JSONSchemaProps) string {
	switch {
	case s.XIntOrString:
		return "integer or string"
	case s.Type == "array" && s.Items != nil && s.Items.Schema != nil:
		return "list of " + typeOf(s.Items.Schema)
	case s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil:
		return "map of " + typeOf(s.AdditionalProperties.Schema)
	case s.Type == "":
		return "any"
	case s.Format != "":
		return s.Type + " (" + s.Format + ")"
	}
	return s.Type
}

// text is a description as one paragraph of a Markdown table's cell: its lines joined, and outside its code spans
// whatever Markdown would take for markup escaped.
func text(description string) string {
	spans := strings.Split(strings.Join(strings.Fields(description), " "), "`")
	for i, span := range spans {
		span = strings.ReplaceAll(span, "|", `\|`)
		if i%2 == 0 || i == len(spans)-1 && len(spans)%2 == 0 {
			span = strings.NewReplacer("<", "&lt;", ">", "&gt;", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`).Replace(span)
		}
		spans[i] = span
	}
	return strings.Join(spans, "`")
}

// Index renders docs/resources.md: every kind with its scope and the first sentence of its description.
func Index(kinds []Kind) string {
	kinds = slices.Clone(kinds)
	sort.SliceStable(kinds, func(i, j int) bool { return kinds[i].Name < kinds[j].Name })
	var b strings.Builder
	b.WriteString(generated)
	b.WriteString("# Resources\n\n## Overview\n\n")
	b.WriteString("This page lists every kind of custom resource Yoink! defines. Each kind's page lists every field of its schema\nwith its type and description. The [concepts](concepts.md) explain how the kinds fit together.\n\n")
	b.WriteString("| Kind | API version | Scope | Description |\n| --- | --- | --- | --- |\n")
	for _, k := range kinds {
		scope := "Namespace"
		if k.Scope == string(apiextensionsv1.ClusterScoped) {
			scope = "Cluster"
		}
		fmt.Fprintf(&b, "| [%s](resources/%s) | `%s/%s` | %s | %s |\n", k.Name, k.File(), k.Group, k.Version, scope, sentence(text(k.Schema.Description)))
	}
	return b.String()
}

// sentence is the first sentence of a paragraph.
func sentence(paragraph string) string {
	if i := strings.Index(paragraph, ". "); i >= 0 {
		return paragraph[:i+1]
	}
	return paragraph
}

func sorted(m map[string]apiextensionsv1.JSONSchemaProps) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
