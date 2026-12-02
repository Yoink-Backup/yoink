package enrollment

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yoink-Backup/yoink/internal/api"
)

var externalPolicies = schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "externalpointpolicies"}

// The names an External DataSet of an ExternalPointPolicy carries.
var (
	// LabelExternalPolicy names the policy whose listing holds the DataSet's points.
	LabelExternalPolicy = api.Key("external-point-policy")
	// AnnotationExternalResource names the resource the points belong to at their maker's, as the store says it.
	AnnotationExternalResource = api.Key("external-resource")
	// AnnotationExternalTier names the tier the store names in the policy's tierAnnotation, absent when it names none.
	AnnotationExternalTier = api.Key("external-tier")
)

// DefaultExternalSuffix follows a store's name in its External DataSet's, unless the policy names another.
const DefaultExternalSuffix = "-external"

// externalPolicy is the spec of an ExternalPointPolicy as enrollment reads it.
type externalPolicy struct {
	ProcedureRef   Procedure `json:"procedureRef"`
	TierAnnotation string    `json:"tierAnnotation"`
	DataSetName    struct {
		Suffix string `json:"suffix"`
	} `json:"dataSetName"`
	Subjects []struct {
		APIVersion           string `json:"apiVersion"`
		Kind                 string `json:"kind"`
		Scope                string `json:"scope"`
		LabelSelector        string `json:"labelSelector"`
		ResourceIDFrom       string `json:"resourceIDFrom"`
		ResourceIDPattern    string `json:"resourceIDPattern"`
		TierAnnotation       string `json:"tierAnnotation"`
		DataSetNamespace     string `json:"dataSetNamespace"`
		DataSetNamespaceFrom string `json:"dataSetNamespaceFrom"`
		NotOwnerWhen         *struct {
			Path   string `json:"path"`
			Equals string `json:"equals"`
		} `json:"notOwnerWhen"`
	} `json:"subjects"`
}

// The states of a store an ExternalPointPolicy selects.
const (
	// ExternalObserved: the store has its External DataSet, which names its resource.
	ExternalObserved = "Observed"
	// ExternalResourceUnknown: the store does not name its resource yet, so it has no DataSet yet.
	ExternalResourceUnknown = "ResourceUnknown"
	// ExternalNotOwner: the store names a resource another store owns; the points are that store's.
	ExternalNotOwner = "NotOwner"
	// ExternalSharedResource: another store of the policy names the same resource as its own and has its DataSet.
	ExternalSharedResource = "SharedResource"
)

// field is the string at a path of keys joined by dots in an object, "" when there is none; a number or a boolean
// reads as it is written.
func field(obj map[string]any, path string) string {
	var v any = obj
	for _, key := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = m[key]
	}
	switch s := v.(type) {
	case string:
		return s
	case bool, int64, float64:
		return fmt.Sprint(s)
	}
	return ""
}

// resourceIDPattern compiles a subject's resourceIDPattern: an RE2 with exactly one capture group, nil when unset.
func resourceIDPattern(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf("its resourceIDPattern %q does not compile: %w", pattern, err)
	}
	if re.NumSubexp() != 1 {
		return nil, fmt.Errorf("its resourceIDPattern %q has %d capture groups, not exactly one capture group", pattern, re.NumSubexp())
	}
	return re, nil
}

// resourceID is the resource a store's field names: the field itself, or the match of the pattern's one group, ""
// when the field does not match.
func resourceID(value string, re *regexp.Regexp) string {
	if re == nil || value == "" {
		return value
	}
	m := re.FindStringSubmatch(value)
	if m == nil {
		return ""
	}
	return m[1]
}

// ReconcileExternal registers one External DataSet per resource the stores of each ExternalPointPolicy name: the
// DataSet stands beside the store's Sealed one, carries the policy and the resource, and is the store's child. It
// creates DataSets and follows a store's resource, and never deletes one. A policy it cannot follow fails alone.
func (c Controller) ReconcileExternal(ctx context.Context) ([]Result, error) {
	var results []Result
	var errs []error
	err := c.listPlatform(ctx, externalPolicies, "", func(o *unstructured.Unstructured) error {
		if o.GetDeletionTimestamp() != nil {
			return nil
		}
		got, err := c.reconcileExternalPolicy(ctx, o)
		results = append(results, got...)
		if err != nil {
			errs = append(errs, fmt.Errorf("external point policy %s: %w", o.GetName(), err))
		}
		return nil
	})
	if err != nil {
		return results, fmt.Errorf("list ExternalPointPolicies: %w", err)
	}
	if len(errs) > 0 {
		return results, fmt.Errorf("%v", errs)
	}
	return results, nil
}

func (c Controller) reconcileExternalPolicy(ctx context.Context, policy *unstructured.Unstructured) ([]Result, error) {
	var p externalPolicy
	if err := api.Decode(policy.Object, &p, "spec"); err != nil {
		return nil, err
	}
	if p.ProcedureRef.Kind != "ClusterBackupProcedure" || p.ProcedureRef.Name == "" {
		return nil, fmt.Errorf("it names no ClusterBackupProcedure")
	}
	proc, err := c.Platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Get(ctx, p.ProcedureRef.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("its procedure: %w", err)
	}
	var recipe struct {
		Points       string    `json:"points"`
		SubjectTypes []subject `json:"subjectTypes"`
	}
	if err := api.Decode(proc.Object, &recipe, "spec"); err != nil {
		return nil, err
	}
	if recipe.Points != api.PointsExternal {
		return nil, fmt.Errorf("its procedure %s is none of External points", p.ProcedureRef.Name)
	}
	suffix := p.DataSetName.Suffix
	if suffix == "" {
		suffix = DefaultExternalSuffix
	}
	patterns := make([]*regexp.Regexp, len(p.Subjects))
	for i, s := range p.Subjects {
		if patterns[i], err = resourceIDPattern(s.ResourceIDPattern); err != nil {
			return nil, fmt.Errorf("%s %s: %w", s.APIVersion, s.Kind, err)
		}
	}
	var results []Result
	owners := map[string]string{} // resource => the store that has its DataSet
	for si, s := range p.Subjects {
		if !slices.ContainsFunc(recipe.SubjectTypes, func(t subject) bool { return t.APIVersion == s.APIVersion && t.Kind == s.Kind }) {
			return results, fmt.Errorf("its procedure %s does not accept %s %s", p.ProcedureRef.Name, s.APIVersion, s.Kind)
		}
		gvr, namespaced, served, err := c.discoverKind(s.APIVersion, s.Kind)
		if err != nil {
			return results, err
		}
		if !served {
			continue // the kind's API is not served (yet): nothing to observe
		}
		if namespaced == (s.Scope == "Cluster") {
			return results, fmt.Errorf("%s %s: policy scope does not match discovery", s.APIVersion, s.Kind)
		}
		var stores []unstructured.Unstructured
		opts := metav1.ListOptions{LabelSelector: s.LabelSelector, Limit: 200}
		for {
			page, err := c.Platform.Resource(gvr).List(ctx, opts)
			if err != nil {
				return results, fmt.Errorf("list %s: %w", gvr.Resource, err)
			}
			stores = append(stores, page.Items...)
			if opts.Continue = page.GetContinue(); opts.Continue == "" {
				break
			}
		}
		slices.SortFunc(stores, func(a, b unstructured.Unstructured) int {
			return strings.Compare(a.GetNamespace()+"/"+a.GetName(), b.GetNamespace()+"/"+b.GetName())
		})
		for i := range stores {
			store := &stores[i]
			if store.GetDeletionTimestamp() != nil {
				continue
			}
			namespace := store.GetNamespace()
			if !namespaced {
				if namespace = s.DataSetNamespace; namespace == "" {
					namespace = field(store.Object, s.DataSetNamespaceFrom)
				}
			}
			key := subject{Namespace: namespace, APIVersion: s.APIVersion, Kind: s.Kind, Name: store.GetName()}
			result := func(state string) Result {
				return Result{Namespace: namespace, Name: store.GetName() + suffix, State: state, SubjectAPIVersion: s.APIVersion, SubjectKind: s.Kind,
					SubjectName: store.GetName(), Policy: policy.GetName()}
			}
			id := resourceID(field(store.Object, s.ResourceIDFrom), patterns[si])
			switch {
			case s.NotOwnerWhen != nil && field(store.Object, s.NotOwnerWhen.Path) == s.NotOwnerWhen.Equals:
				results = append(results, result(ExternalNotOwner))
				continue
			case id == "" || namespace == "":
				results = append(results, result(ExternalResourceUnknown))
				continue
			case owners[id] != "":
				results = append(results, result(ExternalSharedResource))
				continue
			}
			tierAnnotation := cmp.Or(s.TierAnnotation, p.TierAnnotation)
			tier := ""
			if tierAnnotation != "" {
				tier = store.GetAnnotations()[tierAnnotation]
			}
			state, err := c.observe(ctx, policy.GetName(), p.ProcedureRef, key, store, suffix, id, tier)
			if err != nil {
				return results, err
			}
			if state == ExternalObserved {
				owners[id] = namespace + "/" + store.GetName()
			}
			results = append(results, result(state))
		}
	}
	return results, nil
}

// observe makes sure a store's External DataSet exists and names the store's resource and the tier the store names,
// none when tier is "".
func (c Controller) observe(ctx context.Context, policy string, procedure Procedure, key subject, store *unstructured.Unstructured, suffix, id, tier string) (string, error) {
	name := key.Name + suffix
	held, err := c.Platform.Resource(sets).Namespace(key.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		annotations := map[string]any{AnnotationExternalResource: id, api.Key("enrolled-source-uid"): string(store.GetUID())}
		if tier != "" {
			annotations[AnnotationExternalTier] = tier
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
			"metadata": map[string]any{"name": name, "namespace": key.Namespace,
				"labels":      map[string]any{LabelExternalPolicy: policy},
				"annotations": annotations},
			"spec": map[string]any{"points": api.PointsExternal,
				"subjectRef":   map[string]any{"apiVersion": key.APIVersion, "kind": key.Kind, "name": key.Name},
				"procedureRef": map[string]any{"kind": procedure.Kind, "name": procedure.Name}},
		}}
		obj.SetOwnerReferences(subjectOwner(Match{SubjectNamespace: store.GetNamespace(), Namespace: key.Namespace, APIVersion: key.APIVersion, Kind: key.Kind, Name: key.Name, UID: store.GetUID()}))
		_, err = c.Platform.Resource(sets).Namespace(key.Namespace).Create(ctx, obj, metav1.CreateOptions{FieldManager: "yoink-enrollment"})
		return ExternalObserved, err
	}
	if err != nil {
		return "", err
	}
	spec, err := readRegistration(held)
	if err != nil {
		return "", err
	}
	if spec.Points != api.PointsExternal || held.GetLabels()[LabelExternalPolicy] != policy || spec.SubjectRef != key {
		// a DataSet of that name that is not this store's under this policy: enrollment never takes one over
		return "NameConflict", nil
	}
	heldTier, hasTier := held.GetAnnotations()[AnnotationExternalTier]
	if held.GetAnnotations()[AnnotationExternalResource] == id && heldTier == tier && hasTier == (tier != "") {
		return ExternalObserved, nil
	}
	copy := held.DeepCopy()
	annotations := copy.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[AnnotationExternalResource] = id
	if tier != "" {
		annotations[AnnotationExternalTier] = tier
	} else {
		delete(annotations, AnnotationExternalTier)
	}
	copy.SetAnnotations(annotations)
	_, err = c.Platform.Resource(sets).Namespace(key.Namespace).Update(ctx, copy, metav1.UpdateOptions{FieldManager: "yoink-enrollment"})
	return ExternalObserved, err
}
