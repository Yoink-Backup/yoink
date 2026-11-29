package coordinator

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
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// replacedProcedure is the catalog a point's restore runs from. When the cluster's procedure of the frozen one's kind,
// namespace and name declares the frozen generation replaced (spec.replaces: its uid and generation, its uid alone for
// every generation before the declaring one, the digest of its frozen spec, or allEarlier: every older frozen
// generation of its kind, namespace and name, of this object or of one gone before it was created, which the point's
// run, started before the live object's creation, shows), the point restores, verifies and moves
// into a store with that procedure's actions, artifacts and runtimes: the catalog's procedure becomes the live one,
// projected as a catalog freezes it, and the runtimes its steps name that the point did not freeze are added from the
// cluster. The point's DataSet, target profile, recovery services and frozen runtimes stay as frozen. It returns the
// catalog unchanged and no replacement when none is declared, and refuses one whose artifacts are not all the frozen
// procedure's, of the same type and path, since a restore reads only what the point holds.
func (r *Runner) replacedProcedure(ctx context.Context, c enrollment.CaptureCatalog, catalog []byte, run string) (enrollment.CaptureCatalog, []byte, *api.StepProcedure, error) {
	frozen := c.Procedure
	var live *unstructured.Unstructured
	var err error
	switch frozen.GetKind() {
	case "ClusterBackupProcedure":
		live, err = r.Platform.Resource(api.DataSets.GroupVersion().WithResource("clusterbackupprocedures")).Get(ctx, frozen.GetName(), metav1.GetOptions{})
	case "BackupProcedure":
		live, err = r.Platform.Resource(api.DataSets.GroupVersion().WithResource("backupprocedures")).Namespace(frozen.GetNamespace()).Get(ctx, frozen.GetName(), metav1.GetOptions{})
	default:
		return c, catalog, nil, nil
	}
	if apierrors.IsNotFound(err) {
		return c, catalog, nil, nil
	}
	if err != nil {
		return c, catalog, nil, fmt.Errorf("the procedure %s %s: %w", frozen.GetKind(), frozen.GetName(), err)
	}
	if live.GetUID() == frozen.GetUID() && live.GetGeneration() == frozen.GetGeneration() {
		return c, catalog, nil, nil
	}
	digest, err := procedure.SpecDigest(frozen)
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
	// allEarlier replaces a generation of this object older than the live one, or one of an object of this kind,
	// namespace and name that was gone before the live one was created: the point's run started before that
	older := frozen.GetGeneration() < live.GetGeneration()
	if live.GetUID() != frozen.GetUID() {
		started, err := repository.RunTime(run)
		older = err == nil && started.Before(live.GetCreationTimestamp().Time)
	}
	i := slices.IndexFunc(spec.Replaces, func(rp api.ProcedureReplacement) bool {
		switch {
		case rp.AllEarlier:
			return older
		case rp.Digest != "":
			return rp.Digest == digest
		}
		return rp.UID == string(frozen.GetUID()) && (rp.Generation == frozen.GetGeneration() || rp.Generation == 0 && frozen.GetGeneration() < live.GetGeneration())
	})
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
	projected, err := enrollment.ProjectDeclaration(live)
	if err != nil {
		return c, catalog, nil, failure.Classed(failure.InvalidDeclaration, err)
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
		rt, err := r.liveRuntime(ctx, ref, c.DataSet.GetNamespace())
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

// liveRuntime is the cluster's runtime ref names, a ClusterBackupRuntime or a BackupRuntime of the namespace, projected
// as a catalog freezes it.
func (r *Runner) liveRuntime(ctx context.Context, ref enrollment.Procedure, namespace string) (*unstructured.Unstructured, error) {
	var obj *unstructured.Unstructured
	var err error
	switch ref.Kind {
	case "ClusterBackupRuntime":
		obj, err = r.Platform.Resource(Runtimes).Get(ctx, ref.Name, metav1.GetOptions{})
	case "BackupRuntime":
		obj, err = r.Platform.Resource(NamespacedRuntimes).Namespace(namespace).Get(ctx, ref.Name, metav1.GetOptions{})
	default:
		return nil, fmt.Errorf("no runtime kind %q", ref.Kind)
	}
	if err != nil {
		return nil, err
	}
	return enrollment.ProjectDeclaration(obj)
}
