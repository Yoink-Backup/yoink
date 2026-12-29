package enrollment

import (
	"context"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"

	"github.com/Yoink-Backup/yoink/internal/api"
)

var (
	policies   = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "backupenrollmentpolicies"}
	sets       = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "datasets"}
	namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// Controller discovers Kubernetes resource metadata and registers eligible DataSets.
type Controller struct {
	Cluster   string
	Discovery discovery.ServerResourcesInterface
	Metadata  metadata.Interface
	Platform  dynamic.Interface
	// partial is set by Coverage alone.
	partial *partial
}

// Match describes the enrollment decision for one source under one admin policy.
type Match struct {
	Policy, Tier, Mode, Namespace, Name, APIVersion, Kind, BindingRef string
	UID                                                               types.UID
	Procedure                                                         Procedure
	Resource                                                          schema.GroupVersionResource
	SubjectNamespace                                                  string
}

// Inventory contains facts gathered before applying any registrations. An absent API is reported for later discovery.
type Inventory struct {
	Subjects map[types.UID][]Match
	Unserved []string
}

func (c Controller) resource(s Selector) (schema.GroupVersionResource, bool, error) {
	gvr, namespaced, served, err := c.discoverKind(s.APIVersion, s.Kind)
	if err == nil && served && namespaced != (s.Scope != "Cluster") {
		return schema.GroupVersionResource{}, false, fmt.Errorf("%s %s: policy scope does not match discovery", s.APIVersion, s.Kind)
	}
	return gvr, served, err
}

func (c Controller) discoverKind(version, kind string) (gvr schema.GroupVersionResource, namespaced, served bool, err error) {
	gv, err := schema.ParseGroupVersion(version)
	if err != nil {
		return gvr, false, false, err
	}
	list, err := c.Discovery.ServerResourcesForGroupVersion(version)
	if apierrors.IsNotFound(err) {
		return gvr, false, false, nil
	}
	if err != nil {
		return gvr, false, false, err
	}
	for _, res := range list.APIResources {
		if res.Kind == kind && !strings.Contains(res.Name, "/") {
			return gv.WithResource(res.Name), res.Namespaced, true, nil
		}
	}
	return gvr, false, false, nil
}

// Inspect evaluates all policies against resource metadata before writing anything. A failed list cannot produce a partial enrollment.
func (c Controller) Inspect(ctx context.Context) (Inventory, error) {
	return c.inspect(ctx, nil, nil)
}

func (c Controller) inspect(ctx context.Context, target *subject, proposal *unstructured.Unstructured) (Inventory, error) {
	inv := Inventory{Subjects: map[types.UID][]Match{}}
	if c.Cluster == "" {
		return inv, fmt.Errorf("a cluster identity is required")
	}
	nsCache := map[string]map[string]string{}
	unreadNS := map[string]bool{}
	// the platform's tiers, read once a policy lets an annotation choose one
	var tiers map[string]bool
	known := func(tier string) bool { return tiers == nil || tiers[tier] }
	evaluate := func(o *unstructured.Unstructured) error {
		if o.GetDeletionTimestamp() != nil {
			return nil
		}
		var p Policy
		if err := api.Decode(o.Object, &p, "spec"); err != nil {
			return err
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("enrollment policy %s: %w", o.GetName(), err)
		}
		if p.tierAnnotations() && tiers == nil {
			var err error
			if tiers, err = c.platformTiers(ctx); err != nil {
				return fmt.Errorf("enrollment policy %s: the platform's tiers: %w", o.GetName(), err)
			}
		}
		for _, s := range p.Subjects {
			if target != nil {
				if s.APIVersion != target.APIVersion || s.Kind != target.Kind ||
					(s.Name != "" && s.Name != target.Name) || (s.Namespace != "" && s.Namespace != target.Namespace) ||
					(s.Scope == "Cluster" && s.DataSetNamespace != target.Namespace) {
					continue
				}
				s.Name = target.Name
				if s.Scope != "Cluster" {
					s.Namespace = target.Namespace
				}
			}
			if !c.partial.limit(&s) {
				continue
			}
			gvr, served, err := c.resource(s)
			if err != nil {
				return err
			}
			if !served {
				inv.Unserved = append(inv.Unserved, s.APIVersion+" "+s.Kind)
				continue
			}
			opts := metav1.ListOptions{LabelSelector: s.LabelSelector, Limit: 200}
			if s.Name != "" {
				opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", s.Name).String()
			}
			for {
				page, err := c.Metadata.Resource(gvr).Namespace(s.Namespace).List(ctx, opts)
				if err != nil && c.partial != nil && c.partial.unlistedKind(s, gvr, err) {
					break
				}
				if err != nil {
					return fmt.Errorf("list subject metadata for %s: %w", gvr, err)
				}
				for i := range page.Items {
					obj := &page.Items[i]
					if obj.DeletionTimestamp != nil {
						continue
					}
					ns := obj.Namespace
					if s.Scope == "Cluster" {
						ns = s.DataSetNamespace
					}
					if ns == "" || obj.UID == "" {
						return fmt.Errorf("invalid subject identity for %s", gvr)
					}
					if _, ok := nsCache[ns]; !ok {
						space, err := c.Metadata.Resource(namespaces).Get(ctx, ns, metav1.GetOptions{})
						switch {
						case c.partial.refused(err, "You may not get Namespace "+ns+", so whether its annotations opt its stores out is not known."):
							unreadNS[ns], nsCache[ns] = true, nil
						case err != nil:
							return fmt.Errorf("read enrollment namespace %s: %w", ns, err)
						default:
							nsCache[ns] = space.Annotations
						}
					}
					mode, err := p.decide(c.Cluster, nsCache[ns], obj.Annotations)
					tier, tierErr := p.tier(c.Cluster, nsCache[ns], obj.Annotations, known)
					if err != nil || tierErr != nil {
						mode, tier = "invalidAnnotation", ""
					}
					// the subject's own annotation decides before its namespace's; without it the unread one could
					if _, own := obj.Annotations[p.InstanceAnnotation.Key]; unreadNS[ns] && !own {
						mode = modeUnreadNamespace
					}
					inv.Subjects[obj.UID] = append(inv.Subjects[obj.UID], Match{Policy: o.GetName(), Tier: tier, Mode: mode,
						Resource: gvr, SubjectNamespace: obj.Namespace, UID: obj.UID, Namespace: ns, Name: obj.Name, APIVersion: s.APIVersion, Kind: s.Kind, BindingRef: s.BindingRef, Procedure: p.ProcedureRef})
				}
				opts.Continue = page.Continue
				if opts.Continue == "" {
					break
				}
			}
		}
		return nil
	}
	err := c.listPlatform(ctx, policies, "", func(o *unstructured.Unstructured) error {
		if c.partial != nil {
			c.partial.policies++
		}
		if proposal != nil && o.GetName() == proposal.GetName() {
			return nil
		}
		return evaluate(o)
	})
	if err == nil && proposal != nil {
		err = evaluate(proposal)
	}
	sort.Strings(inv.Unserved)
	return inv, err
}

// platformTiers are the names of the platform's BackupTiers.
func (c Controller) platformTiers(ctx context.Context) (map[string]bool, error) {
	tiers := map[string]bool{}
	err := c.listPlatform(ctx, api.BackupTiers, "", func(o *unstructured.Unstructured) error {
		if o.GetDeletionTimestamp() == nil {
			tiers[o.GetName()] = true
		}
		return nil
	})
	// a tier only says whether an annotation names one, so a Coverage goes on without them
	if c.partial.refused(err, "You may not list BackupTiers, so a tier annotation that names no tier is not found.") {
		return nil, nil
	}
	return tiers, err
}

func (c Controller) listPlatform(ctx context.Context, gvr schema.GroupVersionResource, namespace string, visit func(*unstructured.Unstructured) error) error {
	opts := metav1.ListOptions{Limit: 200}
	for {
		page, err := c.Platform.Resource(gvr).Namespace(namespace).List(ctx, opts)
		if err != nil {
			return err
		}
		for i := range page.Items {
			if err := visit(&page.Items[i]); err != nil {
				return err
			}
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			return nil
		}
	}
}
