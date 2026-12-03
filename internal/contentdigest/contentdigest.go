// Package contentdigest defines a procedure's content digest: one SHA-256 over everything that decides how its steps run,
// the procedure's spec, the spec of every runtime it references (their files and image digests included) and the digest
// of the platform image whose program the steps run with. The coordinator watches it to start a procedure's change tests,
// records it on each Restore (status.procedureDigest), and a deployment may carry the same value as the annotation
// Annotation on its procedure objects, which `yoink check-deployment` verifies.
//
// The digest is "sha256:" and the lowercase hex SHA-256 of the JSON encoding (Go's encoding/json of maps, so keys sorted,
// no white space, <, > and & escaped) of this document:
//
//	{"definition": "yoink-content-digest-v1",
//	 "platformImage": "sha256:<hex>",
//	 "procedure": {"kind": <kind>, "name": <name>, "spec": <spec>},
//	 "runtimes": [{"kind": <kind>, "name": <name>, "spec": <spec>}, ...]}
//
// An object's "namespace" key is present only for a namespaced object. The procedure's spec carries points "Sealed" when
// it sets none, as the API server's default does. The runtimes are those named by a runtimeRef anywhere in the
// procedure's spec, each once, sorted by kind and then name, each spec without its image's sources (spec.image.sources):
// they say where a cluster pulls the image from, such as its own mirror, while the image's digest and platform already
// pin what runs, so one procedure has one digest in every cluster. Text a template renders into the same document (Helm's toJson
// is encoding/json too) gives the same digest.
package contentdigest

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// Definition names this definition of the digest; a later one names itself differently.
const Definition = "yoink-content-digest-v1"

// Annotation is the key of a procedure object's annotation that carries its content digest, as a deployment computes it.
var Annotation = api.Key("content-digest")

var imageDigest = regexp.MustCompile(`(?:^|@)(sha256:[0-9a-f]{64})$`)

// Object is a procedure or a runtime as the digest reads it: its kind, namespace ("" for a cluster object), name and spec.
type Object struct {
	Kind, Namespace, Name string
	Spec                  map[string]any
}

// Ref is a runtimeRef of a procedure's spec.
type Ref struct{ Kind, Name string }

// RuntimeRefs are the runtimes a procedure's spec references anywhere, each once, sorted by kind and then name.
func RuntimeRefs(spec map[string]any) []Ref {
	var refs []Ref
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, inner := range t {
				if ref, ok := inner.(map[string]any); ok && k == "runtimeRef" {
					kind, _ := ref["kind"].(string)
					name, _ := ref["name"].(string)
					if kind != "" && name != "" {
						refs = append(refs, Ref{kind, name})
					}
					continue
				}
				walk(inner)
			}
		case []any:
			for _, inner := range t {
				walk(inner)
			}
		}
	}
	walk(spec)
	slices.SortFunc(refs, func(a, b Ref) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name)) })
	return slices.Compact(refs)
}

// PlatformImageDigest is the digest of a platform image given as a digest or a reference pinned by one.
func PlatformImageDigest(image string) (string, error) {
	m := imageDigest.FindStringSubmatch(image)
	if m == nil {
		return "", fmt.Errorf("platform image %q is not pinned by a sha256 digest", image)
	}
	return m[1], nil
}

// Of is the content digest of a procedure whose steps run with the platform image (a digest or a reference pinned by
// one), given the runtimes it may reference: every runtime it references must be among them.
func Of(procedure Object, runtimes []Object, platformImage string) (string, error) {
	image, err := PlatformImageDigest(platformImage)
	if err != nil {
		return "", err
	}
	spec := map[string]any{}
	for k, v := range procedure.Spec {
		spec[k] = v
	}
	if _, set := spec["points"]; !set {
		spec["points"] = "Sealed"
	}
	used := []any{}
	var errs []error
	for _, ref := range RuntimeRefs(procedure.Spec) {
		i := slices.IndexFunc(runtimes, func(r Object) bool { return r.Kind == ref.Kind && r.Name == ref.Name })
		if i < 0 {
			errs = append(errs, fmt.Errorf("procedure %s: runtime %s/%s not found", procedure.Name, ref.Kind, ref.Name))
			continue
		}
		used = append(used, object(runtimes[i].Kind, runtimes[i].Namespace, runtimes[i].Name, withoutSources(runtimes[i].Spec)))
	}
	if err := errors.Join(errs...); err != nil {
		return "", err
	}
	doc := map[string]any{
		"definition":    Definition,
		"platformImage": image,
		"procedure":     object(procedure.Kind, procedure.Namespace, procedure.Name, spec),
		"runtimes":      used,
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// withoutSources is a runtime's spec without spec.image.sources, the spec itself left as it is.
func withoutSources(spec map[string]any) map[string]any {
	image, ok := spec["image"].(map[string]any)
	if !ok {
		return spec
	}
	out := map[string]any{}
	for k, v := range spec {
		out[k] = v
	}
	pinned := map[string]any{}
	for k, v := range image {
		if k != "sources" {
			pinned[k] = v
		}
	}
	out["image"] = pinned
	return out
}

func object(kind, namespace, name string, spec map[string]any) map[string]any {
	o := map[string]any{"kind": kind, "name": name, "spec": spec}
	if namespace != "" {
		o["namespace"] = namespace
	}
	return o
}
