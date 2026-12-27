// Package crdcheck compares the CustomResourceDefinitions a cluster serves with the ones this build was generated
// with (internal/api/v1alpha2, deploy/charts/yoink/files/crds). A CRD or a served version the build needs that the
// cluster lacks makes the build unable to work; a schema that merely differs is the normal skew of a rollout, in which
// the CRDs and the program change at different moments, and is only reported.
package crdcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"reflect"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/yaml"
)

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// Difference is a served version of a CRD whose schema is not the build's.
type Difference struct {
	CRD     string
	Version string
}

// Optional reports whether the chart installs the CRD only where the hosting turns its feature on, so that a cluster
// or a render without it lacks nothing: Preservations, which exist only where a plan declares a preservation class.
func Optional(crd string) bool {
	return crd == "preservations.backup.yoink-backup.org"
}

// Result is what Check found. Missing names a CRD the cluster lacks ("<name>") or a version of it the cluster does not
// serve ("<name> <version>"); Differing the served versions whose schema differs from the build's. Both are sorted.
type Result struct {
	Missing   []string
	Differing []Difference
}

// Check reads every CRD of expected (one YAML file each) from the cluster and compares each version the build serves.
func Check(ctx context.Context, client dynamic.Interface, expected fs.FS) (Result, error) {
	crds, err := load(expected)
	if err != nil {
		return Result{}, err
	}
	var r Result
	for _, want := range crds {
		name := fmt.Sprint(dig(want, "metadata", "name"))
		got, err := client.Resource(crdResource).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			if !Optional(name) {
				r.Missing = append(r.Missing, name)
			}
			continue
		}
		if err != nil {
			return Result{}, fmt.Errorf("CRD %s: %w", name, err)
		}
		servedVersions := map[string]map[string]any{}
		for _, v := range versions(got.Object) {
			if v["served"] == true {
				servedVersions[fmt.Sprint(v["name"])] = v
			}
		}
		for _, v := range versions(want) {
			if v["served"] != true {
				continue
			}
			version := fmt.Sprint(v["name"])
			s, ok := servedVersions[version]
			if !ok {
				r.Missing = append(r.Missing, name+" "+version)
				continue
			}
			if !same(dig(v, "schema", "openAPIV3Schema"), dig(s, "schema", "openAPIV3Schema")) {
				r.Differing = append(r.Differing, Difference{CRD: name, Version: version})
			}
		}
	}
	sort.Strings(r.Missing)
	sort.Slice(r.Differing, func(i, j int) bool {
		a, b := r.Differing[i], r.Differing[j]
		return a.CRD < b.CRD || a.CRD == b.CRD && a.Version < b.Version
	})
	return r, nil
}

// load reads every *.yaml of dir as one CRD; a nil dir, a binary built without its CRDs, is an error.
func load(dir fs.FS) ([]map[string]any, error) {
	if dir == nil {
		return nil, fmt.Errorf("this binary embeds no CRDs: it was built without deploy/charts/yoink/files/crds")
	}
	files, err := fs.Glob(dir, "*.yaml")
	if err != nil {
		return nil, err
	}
	var crds []map[string]any
	for _, f := range files {
		raw, err := fs.ReadFile(dir, f)
		if err != nil {
			return nil, err
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if crd["kind"] != "CustomResourceDefinition" {
			return nil, fmt.Errorf("%s is no CustomResourceDefinition", f)
		}
		crds = append(crds, crd)
	}
	if len(crds) == 0 {
		return nil, fmt.Errorf("no CRD in the build")
	}
	return crds, nil
}

// Bundle is every CRD of dir as one stream of YAML documents, in the order of their file names, each unchanged; an
// error when dir holds none (a binary built without its CRDs).
func Bundle(dir fs.FS) ([]byte, error) {
	if _, err := load(dir); err != nil {
		return nil, err
	}
	files, err := fs.Glob(dir, "*.yaml")
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, f := range files {
		raw, err := fs.ReadFile(dir, f)
		if err != nil {
			return nil, err
		}
		out = append(out, "---\n"...)
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(string(raw), "---\n"), "\n")...)
		out = append(out, '\n')
	}
	return out, nil
}

func versions(crd map[string]any) []map[string]any {
	var out []map[string]any
	list, _ := dig(crd, "spec", "versions").([]any)
	for _, v := range list {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func dig(o any, path ...string) any {
	for _, p := range path {
		m, ok := o.(map[string]any)
		if !ok {
			return nil
		}
		o = m[p]
	}
	return o
}

// same compares two schemas as JSON values, so that an integer and the same number compare equal.
func same(a, b any) bool {
	return reflect.DeepEqual(normal(a), normal(b))
}

func normal(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}
	return out
}
