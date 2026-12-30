package procedure

import (
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/enrollment"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// FrozenRuntime is a runtime a catalog froze: its kind, namespace (a BackupRuntime's), name and image digest.
type FrozenRuntime struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	Digest    string `json:"digest"`
}

// FrozenProcedure is the procedure a catalog froze: its kind, namespace, name, UID, generation and the SHA-256 of its
// spec.
type FrozenProcedure struct {
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
	Generation int64  `json:"generation"`
	Digest     string `json:"digest"`
}

// Frozen is what a catalog froze that a later declaration may replace: its procedure, nil when it names none, and its
// runtimes with their images, sorted.
func Frozen(c enrollment.CaptureCatalog) (*FrozenProcedure, []FrozenRuntime) {
	var frozen *FrozenProcedure
	if p := c.Procedure; p != nil {
		if digest, err := SpecDigest(p); err == nil {
			frozen = &FrozenProcedure{Kind: p.GetKind(), Namespace: p.GetNamespace(), Name: p.GetName(), UID: string(p.GetUID()), Generation: p.GetGeneration(), Digest: digest}
		}
	}
	var runtimes []FrozenRuntime
	for _, rt := range c.Runtimes {
		if rt == nil {
			continue
		}
		digest, _, _ := unstructured.NestedString(rt.Object, "spec", "image", "digest")
		if digest == "" {
			continue
		}
		f := FrozenRuntime{Kind: rt.GetKind(), Namespace: rt.GetNamespace(), Name: rt.GetName(), Digest: digest}
		if !slices.Contains(runtimes, f) {
			runtimes = append(runtimes, f)
		}
	}
	slices.SortFunc(runtimes, func(a, b FrozenRuntime) int {
		return strings.Compare(a.Kind+"/"+a.Namespace+"/"+a.Name+"@"+a.Digest, b.Kind+"/"+b.Namespace+"/"+b.Name+"@"+b.Digest)
	})
	return frozen, runtimes
}
