package procedure

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Declarations looks up the current declaration of a kind, namespace (empty for a cluster-scoped kind) and name: the
// cluster's live object in a coordinator, the declarations a person names in an offline replay. It returns nil and no
// error when there is none.
type Declarations func(ctx context.Context, kind, namespace, name string) (*unstructured.Unstructured, error)

// ReplaceProcedure is the catalog a point's restore runs from. When the current procedure of the frozen one's kind,
// namespace and name declares the frozen generation replaced (spec.replaces: its uid and generation, its uid alone for
// every generation before the declaring one, the digest of its frozen spec, or allEarlier: every older frozen
// generation of its kind, namespace and name, of this object or of one gone before it was created, which the point's
// run, started before the current object's creation, shows), the point restores, verifies and moves into a store with
// that procedure's actions, artifacts and runtimes: the catalog's procedure becomes the current one, projected as a
// catalog freezes it, and the runtimes its steps name that the point did not freeze are added from the current
// declarations. The point's DataSet, target profile, recovery services and frozen runtimes stay as frozen. It returns
// the catalog unchanged and no replacement when none is declared, and refuses one whose artifacts are not all the
// frozen procedure's, of the same type and path, since a restore reads only what the point holds.
func ReplaceProcedure(ctx context.Context, c enrollment.CaptureCatalog, catalog []byte, run string, current Declarations) (enrollment.CaptureCatalog, []byte, *api.StepProcedure, error) {
	frozen := c.Procedure
	switch frozen.GetKind() {
	case "ClusterBackupProcedure", "BackupProcedure":
	default:
		return c, catalog, nil, nil
	}
	live, err := current(ctx, frozen.GetKind(), frozen.GetNamespace(), frozen.GetName())
	if err != nil {
		return c, catalog, nil, fmt.Errorf("the procedure %s %s: %w", frozen.GetKind(), frozen.GetName(), err)
	}
	if live == nil || live.GetUID() == frozen.GetUID() && live.GetGeneration() == frozen.GetGeneration() {
		return c, catalog, nil, nil
	}
	projected, err := enrollment.ProjectDeclaration(live)
	if err != nil {
		return c, catalog, nil, failure.Classed(failure.InvalidDeclaration, err)
	}
	// a current declaration of the frozen spec runs what the point froze: it replaces nothing
	if !SpecsDiffer(projected, frozen) {
		return c, catalog, nil, nil
	}
	digest, err := SpecDigest(frozen)
	if err != nil {
		return c, catalog, nil, failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the point's frozen procedure: %w", err))
	}
	var spec struct {
		Replaces  []api.ProcedureReplacement `json:"replaces"`
		Runtime   enrollment.Procedure       `json:"runtimeRef"`
		Target    string                     `json:"targetProfileRef"`
		Artifacts map[string]artifactDecl    `json:"artifacts"`
		Actions   map[string][]struct {
			Runtime *enrollment.Procedure `json:"runtimeRef"`
		} `json:"actions"`
	}
	if err := api.Decode(live.Object, &spec, "spec"); err != nil {
		return c, catalog, nil, failure.Classed(failure.InvalidDeclaration, err)
	}
	i := ReplacementIndex(spec.Replaces, live, string(frozen.GetUID()), frozen.GetGeneration(), digest, run)
	if i < 0 {
		return c, catalog, nil, nil
	}
	replaced := &api.StepProcedure{Generation: live.GetGeneration(), Reason: spec.Replaces[i].Reason,
		Replaces: &api.FrozenProcedure{UID: string(frozen.GetUID()), Generation: frozen.GetGeneration(), Digest: digest}}
	refuse := func(why string) error {
		return failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the procedure %s %s generation %d replaces the point's frozen generation %d (%s), but %s",
			frozen.GetKind(), frozen.GetName(), live.GetGeneration(), frozen.GetGeneration(), digest, why))
	}
	var held struct {
		Target    string                  `json:"targetProfileRef"`
		Artifacts map[string]artifactDecl `json:"artifacts"`
	}
	if err := api.Decode(frozen.Object, &held, "spec"); err != nil {
		return c, catalog, nil, failure.Classed(failure.InvalidDeclaration, err)
	}
	for _, name := range slices.Sorted(maps.Keys(spec.Artifacts)) {
		if a, ok := held.Artifacts[name]; !ok || a != spec.Artifacts[name] {
			return c, catalog, nil, refuse(fmt.Sprintf("its artifact %s (%s %s) is not one the point holds", name, spec.Artifacts[name].Type, spec.Artifacts[name].Path))
		}
	}
	if spec.Target != held.Target {
		return c, catalog, nil, refuse(fmt.Sprintf("it restores into the target profile %s, the point into %s", spec.Target, held.Target))
	}
	out := c
	out.Procedure = projected
	out.Runtimes = slices.Clone(c.Runtimes)
	refs := []enrollment.Procedure{spec.Runtime}
	for _, steps := range spec.Actions {
		for _, s := range steps {
			if s.Runtime != nil {
				refs = append(refs, *s.Runtime)
			}
		}
	}
	for _, ref := range refs {
		if slices.ContainsFunc(out.Runtimes, func(rt *unstructured.Unstructured) bool { return rt.GetKind() == ref.Kind && rt.GetName() == ref.Name }) {
			continue
		}
		rt, err := currentRuntime(ctx, current, ref, c.DataSet.GetNamespace())
		if err != nil {
			return c, catalog, nil, refuse(fmt.Sprintf("its runtime %s %s: %v", ref.Kind, ref.Name, err))
		}
		out.Runtimes = append(out.Runtimes, rt)
	}
	slices.SortFunc(out.Runtimes, func(a, b *unstructured.Unstructured) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetName(), b.GetName()))
	})
	raw, err := json.Marshal(out)
	if err != nil {
		return c, catalog, nil, err
	}
	return out, raw, replaced, nil
}

// artifactDecl is what a procedure declares of an artifact that a replacement must hold alike.
type artifactDecl struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// currentRuntime is the current runtime ref names, a ClusterBackupRuntime or a BackupRuntime of the namespace,
// projected as a catalog freezes it.
func currentRuntime(ctx context.Context, current Declarations, ref enrollment.Procedure, namespace string) (*unstructured.Unstructured, error) {
	switch ref.Kind {
	case "ClusterBackupRuntime":
		namespace = ""
	case "BackupRuntime":
	default:
		return nil, fmt.Errorf("no runtime kind %q", ref.Kind)
	}
	obj, err := current(ctx, ref.Kind, namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("no %s %s is declared", ref.Kind, ref.Name)
	}
	return enrollment.ProjectDeclaration(obj)
}

// RuntimeReplacements are the current runtimes that declare one of the catalog's frozen runtime images replaced, by
// the frozen runtime and digest: the runtime of the same kind, name and namespace, whose spec.replaces lists it,
// projected as a catalog freezes a declaration so that the step's plan never holds the current object's volatile fields.
func RuntimeReplacements(ctx context.Context, c enrollment.CaptureCatalog, current Declarations) (map[ReplacementKey]Replacement, error) {
	found := map[ReplacementKey]Replacement{}
	for _, frozen := range c.Runtimes {
		if frozen == nil {
			continue
		}
		switch frozen.GetKind() {
		case "ClusterBackupRuntime", "BackupRuntime":
		default:
			continue
		}
		live, err := current(ctx, frozen.GetKind(), frozen.GetNamespace(), frozen.GetName())
		if err != nil {
			return nil, fmt.Errorf("the runtime %s %s: %w", frozen.GetKind(), frozen.GetName(), err)
		}
		if live == nil {
			continue
		}
		var frozenSpec, liveSpec struct {
			Image struct {
				Digest string `json:"digest"`
			} `json:"image"`
			Replaces []api.RuntimeReplacement `json:"replaces"`
		}
		if api.Decode(frozen.Object, &frozenSpec, "spec") != nil || api.Decode(live.Object, &liveSpec, "spec") != nil {
			continue
		}
		for _, rp := range liveSpec.Replaces {
			if rp.Digest != frozenSpec.Image.Digest {
				continue
			}
			projected, err := enrollment.ProjectDeclaration(live)
			if err != nil {
				return nil, fmt.Errorf("the runtime %s %s: %w", frozen.GetKind(), frozen.GetName(), err)
			}
			// naming its own image, the runtime replaces its earlier declarations of that image: only a point frozen
			// with another spec (its files, its path) runs the current one
			if liveSpec.Image.Digest == rp.Digest && !SpecsDiffer(projected, frozen) {
				continue
			}
			key := ReplacementKey{Kind: frozen.GetKind(), Namespace: frozen.GetNamespace(), Name: frozen.GetName(), Digest: rp.Digest}
			found[key] = Replacement{Runtime: projected, Reason: rp.Reason}
		}
	}
	return found, nil
}

// ReplacementIndex is the index of the current procedure's replacement (spec.replaces) that takes over a point frozen
// with the generation (frozenUID, frozenGeneration, digest of its spec) in the repository run run, -1 for none.
// allEarlier replaces a generation of this object older than the current one, or one of an object of its kind,
// namespace and name that was gone before the current one was created: the point's run started before that.
func ReplacementIndex(replaces []api.ProcedureReplacement, current *unstructured.Unstructured, frozenUID string, frozenGeneration int64, digest, run string) int {
	older := frozenGeneration < current.GetGeneration()
	if string(current.GetUID()) != frozenUID {
		started, err := repository.RunTime(run)
		older = err == nil && started.Before(current.GetCreationTimestamp().Time)
	}
	return slices.IndexFunc(replaces, func(rp api.ProcedureReplacement) bool {
		switch {
		case rp.AllEarlier:
			return older
		case rp.Digest != "":
			return rp.Digest == digest
		}
		return rp.UID == frozenUID && (rp.Generation == frozenGeneration || rp.Generation == 0 && frozenGeneration < current.GetGeneration())
	})
}
