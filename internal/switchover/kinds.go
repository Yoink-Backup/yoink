package switchover

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/deploy"
)

// ConditionTypesAnnotation is the annotation of a CustomResourceDefinition that names, comma-separated, every
// condition type its controllers set on its objects. The platform's CRDs carry it; a hosting may add it to the CRDs it
// gives switchover plan, so that a wait on a condition the kind never sets is refused before the run.
const ConditionTypesAnnotation = "backup.yoink-backup.org/condition-types"

// kind is what a CustomResourceDefinition says of the conditions of its objects.
type kind struct {
	// declared: the CRD names the condition types it sets (types); otherwise conditions tells whether its status
	// schema has conditions at all
	declared, conditions bool
	types                []string
}

// crd is the part of a CustomResourceDefinition the review reads.
type crd struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Group string `json:"group"`
		Names struct {
			Plural string `json:"plural"`
		} `json:"names"`
		Versions []struct {
			Served bool `json:"served"`
			Schema struct {
				OpenAPIV3Schema struct {
					Properties struct {
						Status struct {
							Properties map[string]json.RawMessage `json:"properties"`
						} `json:"status"`
					} `json:"properties"`
				} `json:"openAPIV3Schema"`
			} `json:"schema"`
		} `json:"versions"`
	} `json:"spec"`
}

// resource is the CRD's resource as an action names it, <group>/<plural>.
func (c crd) resource() string { return c.Spec.Group + "/" + c.Spec.Names.Plural }

func (c crd) kind() kind {
	if v, ok := c.Metadata.Annotations[ConditionTypesAnnotation]; ok {
		var types []string
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				types = append(types, t)
			}
		}
		return kind{declared: true, conditions: len(types) > 0, types: types}
	}
	k := kind{}
	for _, v := range c.Spec.Versions {
		if _, ok := v.Schema.OpenAPIV3Schema.Properties.Status.Properties["conditions"]; ok && v.Served {
			k.conditions = true
		}
	}
	return k
}

// platformKinds are the platform's own kinds, from the CRDs this program carries.
var platformKinds = func() map[string]kind {
	out := map[string]kind{}
	files, _ := fs.Glob(deploy.CRDs, "*.yaml")
	for _, name := range files {
		raw, err := fs.ReadFile(deploy.CRDs, name)
		if err != nil {
			continue
		}
		var c crd
		if yaml.Unmarshal(raw, &c) == nil && c.Kind == "CustomResourceDefinition" {
			out[c.resource()] = c.kind()
		}
	}
	return out
}()

// kindOf is what the review knows of a resource's kind: a CRD of the files first, as the target cluster serves it,
// else the platform's own; false when neither declares it (a built-in kind, or a CRD the files do not hold).
func (b *Bundle) kindOf(resource string) (kind, bool) {
	if k, ok := b.kinds[resource]; ok {
		return k, true
	}
	k, ok := platformKinds[resource]
	return k, ok
}

// waitProblems are the problems of an action step that waits on a condition its resource's kind never sets.
func (b *Bundle) waitProblems(wait *waitParams, params map[string]any) []string {
	if wait == nil {
		return nil
	}
	resource, _ := params[wait.resource].(string)
	condition, _ := params[wait.condition].(string)
	typ, _, _ := strings.Cut(condition, "=")
	if resource == "" || typ == "" {
		return nil
	}
	k, known := b.kindOf(resource)
	switch {
	case !known:
		return nil
	case !k.conditions:
		return []string{fmt.Sprintf("waits on the condition %s of %s, whose kind reports no conditions: wait on a field of its status instead", typ, resource)}
	case k.declared && !slices.Contains(k.types, typ):
		return []string{fmt.Sprintf("waits on the condition %s of %s, which its kind never sets (it sets %s): wait on one of those or on a field of its status", typ, resource, strings.Join(k.types, ", "))}
	}
	return nil
}

// waitParams are the parameters of an action that waits on a condition (SwitchoverActionSpec.Waits).
type waitParams struct{ resource, condition string }
