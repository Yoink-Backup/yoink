package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Every Pod of a run that mounts its run volume runs on the node of the run's stream server (streams.go), so the server
// must land where each volume the run's steps mount can be attached: the run volume, which a StorageClass that waits
// for its first consumer provisions where the server lands, and each frozen copy a step's binding gets of a claim
// (a grant's volumeSnapshot), which stays in the zone of the claim it is copied from. Before the run creates its server,
// the coordinator reads where each of those may be attached, a bound volume's node affinity or its StorageClass's
// allowed topologies, and requires the nodes all of them allow for the server and the steps. Constraints that no node
// can meet together, such as two zonal claims in different zones, fail the run at once with both named.

// placement is where one volume of a run may be attached: its description and its nodes, nil for anywhere.
type placement struct {
	what  string
	nodes *core.NodeSelector
}

// runNodes are the nodes where every volume of the run can be attached together: the run volume and the claims the
// run's steps get frozen copies of. nil requires nothing; a failure of the class InvalidDeclaration names the volumes
// that cannot meet.
func (r *Runner) runNodes(ctx context.Context, ns, runVolume string, claims []string) (*core.NodeSelector, error) {
	var places []placement
	if runVolume != "" {
		p, err := r.claimPlacement(ctx, ns, runVolume, r.StorageClass)
		if err != nil {
			return nil, err
		}
		places = append(places, placement{"the run volume " + runVolume, p})
	}
	for _, claim := range claims {
		p, err := r.claimPlacement(ctx, ns, claim, "")
		if err != nil {
			return nil, err
		}
		places = append(places, placement{"the claim " + claim + ", whose copy a step mounts", p})
	}
	var nodes *core.NodeSelector
	var constrained []string
	for _, p := range places {
		if p.nodes == nil {
			continue
		}
		constrained = append(constrained, fmt.Sprintf("%s (%s)", p.what, describeNodes(p.nodes)))
		if nodes = intersectNodes(nodes, p.nodes); len(nodes.NodeSelectorTerms) == 0 {
			return nil, unplaceable{failure.Classed(failure.InvalidDeclaration, fmt.Errorf("the run's volumes cannot be attached on one node: %s", strings.Join(constrained, "; ")))}
		}
	}
	return nodes, nil
}

// claimPlacement is where a claim of the namespace may be attached: its bound volume's node affinity, else its
// StorageClass's allowed topologies (class names the class of a claim that does not exist yet). nil allows any node.
func (r *Runner) claimPlacement(ctx context.Context, ns, name, class string) (*core.NodeSelector, error) {
	claim, err := r.Kube.CoreV1().PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, err
	case claim.Spec.VolumeName != "":
		pv, err := r.Kube.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if a := pv.Spec.NodeAffinity; a != nil && a.Required != nil {
			return a.Required.DeepCopy(), nil
		}
		return nil, nil
	case claim.Spec.StorageClassName != nil:
		class = *claim.Spec.StorageClassName
	}
	sc, err := r.storageClass(ctx, class)
	if err != nil || sc == nil {
		return nil, err
	}
	return allowedNodes(sc.AllowedTopologies), nil
}

// storageClass is the class of this name, or the cluster's default for none; nil when there is none or the coordinator
// may not read it.
func (r *Runner) storageClass(ctx context.Context, name string) (*storage.StorageClass, error) {
	if name != "" {
		sc, err := r.Kube.StorageV1().StorageClasses().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return nil, nil
		}
		return sc, err
	}
	list, err := r.Kube.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		if list.Items[i].Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

// allowedNodes are the nodes a StorageClass's allowed topologies name, nil for none.
func allowedNodes(topologies []core.TopologySelectorTerm) *core.NodeSelector {
	if len(topologies) == 0 {
		return nil
	}
	s := &core.NodeSelector{}
	for _, t := range topologies {
		var term core.NodeSelectorTerm
		for _, e := range t.MatchLabelExpressions {
			term.MatchExpressions = append(term.MatchExpressions, core.NodeSelectorRequirement{Key: e.Key, Operator: core.NodeSelectorOpIn, Values: slices.Clone(e.Values)})
		}
		s.NodeSelectorTerms = append(s.NodeSelectorTerms, term)
	}
	return s
}

// intersectNodes are the nodes both selectors allow: each term of a with each of b, dropping a pair whose expressions
// of one key allow no value together. nil allows any node.
func intersectNodes(a, b *core.NodeSelector) *core.NodeSelector {
	if a == nil {
		return b.DeepCopy()
	}
	if b == nil {
		return a.DeepCopy()
	}
	out := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{}}
	for _, ta := range a.NodeSelectorTerms {
		for _, tb := range b.NodeSelectorTerms {
			t := core.NodeSelectorTerm{
				MatchExpressions: append(slices.Clone(ta.MatchExpressions), tb.MatchExpressions...),
				MatchFields:      append(slices.Clone(ta.MatchFields), tb.MatchFields...),
			}
			if satisfiable(t) {
				out.NodeSelectorTerms = append(out.NodeSelectorTerms, t)
			}
		}
	}
	return out
}

// satisfiable tells whether a term's In expressions of each key allow a value together.
func satisfiable(t core.NodeSelectorTerm) bool {
	for _, reqs := range [][]core.NodeSelectorRequirement{t.MatchExpressions, t.MatchFields} {
		allowed := map[string][]string{}
		for _, e := range reqs {
			if e.Operator != core.NodeSelectorOpIn {
				continue
			}
			values, seen := allowed[e.Key]
			if !seen {
				allowed[e.Key] = slices.Clone(e.Values)
				continue
			}
			allowed[e.Key] = slices.DeleteFunc(values, func(v string) bool { return !slices.Contains(e.Values, v) })
		}
		for _, values := range allowed {
			if len(values) == 0 {
				return false
			}
		}
	}
	return true
}

// describeNodes names what a selector requires, such as topology.kubernetes.io/zone in zone-b.
func describeNodes(s *core.NodeSelector) string {
	var terms []string
	for _, t := range s.NodeSelectorTerms {
		var parts []string
		for _, e := range append(slices.Clone(t.MatchExpressions), t.MatchFields...) {
			parts = append(parts, fmt.Sprintf("%s %s %s", e.Key, strings.ToLower(string(e.Operator)), strings.Join(e.Values, ",")))
		}
		terms = append(terms, strings.Join(parts, " and "))
	}
	return strings.Join(terms, " or ")
}

// boundClaims are the claims of the namespace that the bound actions' grants freeze a copy of (volumeSnapshot): each
// binding names its declaration and, by source, the object its grant resolves on.
func (r *Runner) boundClaims(ctx context.Context, ns string, binds []string, bindings map[string]bindingRef, source func(bindingRef) (*unstructured.Unstructured, error)) ([]string, error) {
	var claims []string
	for _, bind := range binds {
		b, ok := bindings[bind]
		if bind == "" || !ok || b.GrantRef == "" || b.ConfigRef == "" {
			continue
		}
		g, _, err := r.bindingResources(ctx, b.GrantRef, b.ConfigRef)
		if err != nil {
			return nil, declaration(err)
		}
		src, err := source(b)
		if err != nil {
			return nil, err
		}
		if src == nil {
			continue
		}
		granted, err := g.Resolve(ns, src)
		if err != nil {
			return nil, declaration(err)
		}
		if granted.Claim != "" && !slices.Contains(claims, granted.Claim) {
			claims = append(claims, granted.Claim)
		}
	}
	return claims, nil
}

// restoreClaims are the claims a Restore's steps get frozen copies of: a recover's of its subject, an into's and a
// beside's of the store it writes, as far as that store exists yet.
func (r *Runner) restoreClaims(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, status restoreStatus) ([]string, error) {
	var spec restoreSpec
	if err := api.Decode(restore.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	var proc struct {
		IntoBindings    map[string]bindingRef `json:"intoBindings"`
		RecoverBindings map[string]bindingRef `json:"recoverBindings"`
		Actions         struct {
			Into    []stepAction `json:"into"`
			Recover []stepAction `json:"recover"`
		} `json:"actions"`
	}
	if c.Procedure == nil {
		return nil, nil
	}
	if err := api.Decode(c.Procedure.Object, &proc, "spec"); err != nil {
		return nil, declaration(err)
	}
	ns := restore.GetNamespace()
	switch spec.Mode {
	case api.ModeRecover:
		var binds []string
		for _, a := range proc.Actions.Recover {
			binds = append(binds, a.Bind)
		}
		return r.boundClaims(ctx, ns, binds, proc.RecoverBindings, func(bindingRef) (*unstructured.Unstructured, error) {
			return r.currentStore(ctx, restore, spec)
		})
	case api.ModeInto, api.ModeBeside:
		var binds []string
		for _, a := range proc.Actions.Into {
			binds = append(binds, a.Bind)
		}
		return r.boundClaims(ctx, ns, binds, proc.IntoBindings, func(bindingRef) (*unstructured.Unstructured, error) {
			target, err := r.writeTarget(ctx, ns, spec, status)
			if err != nil && !transient(err) {
				// a store a beside has not made yet holds no claim to copy
				return nil, nil
			}
			return target, err
		})
	}
	return nil, nil
}

// captureClaims are the claims a capture's bound steps get frozen copies of.
func (r *Runner) captureClaims(ctx context.Context, c enrollment.CaptureCatalog, proc procedureSpec) ([]string, error) {
	var binds []string
	for _, raw := range proc.Actions.Capture {
		var action struct {
			Bind string `json:"bind"`
		}
		if err := json.Unmarshal(raw, &action); err != nil {
			return nil, declaration(err)
		}
		binds = append(binds, action.Bind)
	}
	bindings := map[string]bindingRef{}
	for name, b := range proc.CaptureBindings {
		bindings[name] = bindingRef{From: b.From, GrantRef: b.GrantRef, ConfigRef: b.ConfigRef}
	}
	return r.boundClaims(ctx, c.DataSet.GetNamespace(), binds, bindings, func(b bindingRef) (*unstructured.Unstructured, error) {
		src, err := r.bindingSource(ctx, c, b.From)
		if err != nil {
			return nil, declaration(err)
		}
		return src, nil
	})
}

// unplaceable is a run whose volumes no node can attach together.
type unplaceable struct{ error }

func (u unplaceable) Unwrap() error { return u.error }

// isUnplaceable tells whether a run failed because its volumes cannot meet on one node.
func isUnplaceable(err error) bool {
	var u unplaceable
	return errors.As(err, &u)
}

// captureNodes are the nodes a capture's Pods run on: where its run volume and every claim its steps get a frozen
// copy of can be attached together.
func (r *Runner) captureNodes(ctx context.Context, backup *unstructured.Unstructured, c enrollment.CaptureCatalog, proc procedureSpec) (*core.NodeSelector, error) {
	claims, err := r.captureClaims(ctx, c, proc)
	if err != nil {
		return nil, err
	}
	return r.runNodes(ctx, backup.GetNamespace(), runVolumeName(backup), claims)
}

// restoreNodes are the nodes a Restore's Pods that mount its run volume run on: where the run volume and every claim
// its steps get a frozen copy of can be attached together. A binding that does not resolve yet requires nothing here:
// its step's preparation fails with the reason.
func (r *Runner) restoreNodes(ctx context.Context, restore *unstructured.Unstructured, c enrollment.CaptureCatalog, status restoreStatus) (*core.NodeSelector, error) {
	claims, err := r.restoreClaims(ctx, restore, c, status)
	if err != nil {
		if transient(err) {
			return nil, err
		}
		claims = nil
	}
	return r.runNodes(ctx, restore.GetNamespace(), runVolumeName(restore), claims)
}
