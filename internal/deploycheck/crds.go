package deploycheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/crdcheck"
	"github.com/Yoink-Backup/yoink/internal/crdcompat"
)

// crdSchemas compares every CRD of the build (one YAML file each in crds) with the one of the same name the render
// carries, in each version the build serves: every field of the build's schema must be in the render's, with a type,
// values and required fields that take what the build writes (internal/crdcompat), or the API server prunes or refuses
// what the build's components write and read. A render's schema may take more, as newer CRDs do. A render that carries
// none of the build's CRDs applies them another way and is not compared; one that carries some must carry every CRD
// and version the build serves. It returns how many versions it compared.
func crdSchemas(objects []object, crds fs.FS) (int, error) {
	files, err := fs.Glob(crds, "*.yaml")
	if err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, errors.New("the build embeds no CRDs")
	}
	rendered := map[string]object{}
	for _, o := range objects {
		if o.kind() == "CustomResourceDefinition" && strings.HasPrefix(fmt.Sprint(o["apiVersion"]), "apiextensions.k8s.io/") {
			rendered[o.metadata("name")] = o
		}
	}
	build, render := map[string][]byte{}, map[string][]byte{}
	var missing []string
	compared, carried := 0, false
	for _, f := range files {
		raw, err := fs.ReadFile(crds, f)
		if err != nil {
			return 0, err
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			return 0, fmt.Errorf("the build's CRD %s: %w", f, err)
		}
		name := object(crd).metadata("name")
		got, ok := rendered[name]
		carried = carried || ok
		if !ok && crdcheck.Optional(name) {
			continue
		}
		served := servedVersions(crd)
		for _, v := range served {
			switch {
			case !ok:
				missing = append(missing, name)
			case !slices.ContainsFunc(servedVersions(got), func(g map[string]any) bool { return g["name"] == v["name"] }):
				missing = append(missing, fmt.Sprintf("%s %v", name, v["name"]))
			default:
				compared++
			}
		}
		if !ok {
			continue
		}
		// only the versions the build serves are its to compare; crdcompat reads one CRD per file, JSON or YAML
		spec, _ := crd["spec"].(map[string]any)
		versions := make([]any, 0, len(served))
		for _, v := range served {
			versions = append(versions, v)
		}
		spec["versions"] = versions
		if build[name], err = json.Marshal(crd); err != nil {
			return 0, err
		}
		if render[name], err = json.Marshal(map[string]any(got)); err != nil {
			return 0, fmt.Errorf("the render's CRD %s: %w", name, err)
		}
	}
	if !carried {
		return 0, nil
	}
	var errs []error
	for _, m := range slices.Compact(missing) {
		errs = append(errs, fmt.Errorf("the render serves no %s, which the build needs", m))
	}
	unfit, err := crdcompat.Breaking(build, render, nil)
	if err != nil {
		return 0, err
	}
	for _, u := range unfit {
		// <crd> <version> <path>: what, from the build's schema to the render's; a field it removes is pruned
		errs = append(errs, fmt.Errorf("the render's CRD %s, against the build's", u))
	}
	return compared, errors.Join(errs...)
}

// servedVersions are the versions a CRD serves.
func servedVersions(crd map[string]any) []map[string]any {
	spec, _ := crd["spec"].(map[string]any)
	list, _ := spec["versions"].([]any)
	var out []map[string]any
	for _, v := range list {
		if m, ok := v.(map[string]any); ok && m["served"] == true {
			out = append(out, m)
		}
	}
	return out
}
