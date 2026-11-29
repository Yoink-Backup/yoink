// Package crdcompat finds the changes of the generated CRDs that objects of their earlier schema may no longer fit. A
// deployment applies the CRDs and the objects it declares together, and a server-side apply types each live object
// against the new CRD first: an object whose field changed its type, a field the new schema drops, an enum value it no
// longer takes or a field it newly requires fails the whole apply (a procedure's beside, which went from a string to an
// object, stopped every cluster's backup deployment). Such a change belongs in a new version, or comes with a migration
// of the live objects that the allow file names.
package crdcompat

import (
	"bufio"
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// Allowed are the breaking changes that come with an explicit migration, by CRD, version and path.
type Allowed map[[3]string]bool

// ParseAllowed reads an allow file: one change per line, "<crd> <version> <path> <migration>", the path as Breaking
// prints it; blank lines and lines that start with # are comments. A line without its migration is refused.
func ParseAllowed(text string) (Allowed, error) {
	out := Allowed{}
	s := bufio.NewScanner(strings.NewReader(text))
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			return nil, fmt.Errorf("%q: an allowance names its CRD, version, path and the migration that makes it safe", line)
		}
		out[[3]string{fields[0], fields[1], fields[2]}] = true
	}
	return out, s.Err()
}

type schema = map[string]any

// versions reads the CRDs of a set of files: each CRD's versions' schemas by version name, by the CRD's name.
func versions(files map[string][]byte) (map[string]map[string]schema, error) {
	out := map[string]map[string]schema{}
	for name, raw := range files {
		for _, doc := range bytes.Split(raw, []byte("\n---")) {
			var crd struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Spec struct {
					Versions []struct {
						Name   string `json:"name"`
						Schema struct {
							OpenAPIV3Schema schema `json:"openAPIV3Schema"`
						} `json:"schema"`
					} `json:"versions"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal(doc, &crd); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			if crd.Kind != "CustomResourceDefinition" {
				continue
			}
			vs := map[string]schema{}
			for _, v := range crd.Spec.Versions {
				vs[v.Name] = v.Schema.OpenAPIV3Schema
			}
			out[crd.Metadata.Name] = vs
		}
	}
	return out, nil
}

// Breaking lists every change of the CRDs from old to new, files by name, that objects of the old schema may no longer
// fit, in each version both declare, less those allowed, sorted.
func Breaking(old, new map[string][]byte, allowed Allowed) ([]string, error) {
	before, err := versions(old)
	if err != nil {
		return nil, err
	}
	after, err := versions(new)
	if err != nil {
		return nil, err
	}
	var out []string
	for name, vs := range before {
		for version, s := range vs {
			n, ok := after[name][version]
			if !ok {
				continue
			}
			for _, d := range differences(s, n, "") {
				path := d[0]
				if path == "" {
					path = "."
				}
				if !allowed[[3]string{name, version, path}] {
					out = append(out, fmt.Sprintf("%s %s %s: %s", name, version, path, d[1]))
				}
			}
		}
	}
	sort.Strings(out)
	return slices.Compact(out), nil
}

// narrowed is what one node's new schema refuses of the old one's values, apart from its children.
func narrowed(old, new schema, path string) [][2]string {
	if ot, nt := old["type"], new["type"]; ot != nil && nt != nil && ot != nt {
		return [][2]string{{path, fmt.Sprintf("type %v becomes %v", ot, nt)}}
	}
	var out [][2]string
	oe, oldEnum := old["enum"].([]any)
	ne, newEnum := new["enum"].([]any)
	switch {
	case oldEnum && newEnum:
		for _, v := range oe {
			if !slices.Contains(ne, v) {
				out = append(out, [2]string{path, fmt.Sprintf("no longer takes %v", v)})
			}
		}
	case newEnum:
		out = append(out, [2]string{path, "newly restricts its values"})
	}
	var added []string
	for _, r := range stringList(new["required"]) {
		if !slices.Contains(stringList(old["required"]), r) {
			added = append(added, r)
		}
	}
	if len(added) > 0 {
		sort.Strings(added)
		out = append(out, [2]string{path, "newly requires " + strings.Join(added, ", ")})
	}
	return out
}

// differences is what the new schema no longer takes of the old one, as (path, what) pairs.
func differences(old, new schema, path string) [][2]string {
	out := narrowed(old, new, path)
	if len(out) > 0 && strings.HasPrefix(out[0][1], "type ") {
		return out
	}
	// a node that preserves unknown fields takes any children, but still only values of its own type
	preserves, _ := new["x-kubernetes-preserve-unknown-fields"].(bool)
	newProps, hasProps := new["properties"].(map[string]any)
	if preserves && !hasProps {
		return out
	}
	oldProps, _ := old["properties"].(map[string]any)
	for _, name := range sortedKeys(oldProps) {
		o, _ := oldProps[name].(map[string]any)
		n, ok := newProps[name].(map[string]any)
		if !ok {
			if !preserves {
				out = append(out, [2]string{path + "." + name, "removed"})
			}
			continue
		}
		out = append(out, differences(o, n, path+"."+name)...)
	}
	if o, ok := old["items"].(map[string]any); ok {
		if n, ok := new["items"].(map[string]any); ok {
			out = append(out, differences(o, n, path+"[]")...)
		}
	}
	if o, ok := old["additionalProperties"].(map[string]any); ok {
		if n, ok := new["additionalProperties"].(map[string]any); ok {
			out = append(out, differences(o, n, path+"{}")...)
		}
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// stringList is a JSON list of strings, nil for anything else.
func stringList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
