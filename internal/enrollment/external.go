package enrollment

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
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
	// AnnotationExternalPointResource marks the External DataSet of a policy's resource, which no Kubernetes object
	// stands for: enrollment deletes it when the policy no longer names the resource.
	AnnotationExternalPointResource = api.Key("external-point-resource")
)

// ConditionResourceConflict is the ExternalPointPolicy condition that is True while a resource of the policy names
// the DataSet a subject's store has; the resource then gets none, and the DataSet keeps its one owner.
const ConditionResourceConflict = "ResourceConflict"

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
	Resources []struct {
		ResourceID string `json:"resourceID"`
		DataSet    struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"dataSet"`
		Tier string `json:"tier"`
	} `json:"resources"`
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
	// ExternalResourceConflict: a resource of the policy names the DataSet a subject's store has; it gets none.
	ExternalResourceConflict = "ResourceConflict"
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
	return c.reconcileResources(ctx, policy, p, results)
}

// reconcileResources keeps the External DataSets of a policy's resources, the stores no Kubernetes object stands
// for: one per resource, of the name it gives, and none for a resource whose DataSet a subject's store has, which the
// policy's condition ResourceConflict names. A DataSet whose resource the policy no longer names is deleted. It reads
// no store kind.
func (c Controller) reconcileResources(ctx context.Context, policy *unstructured.Unstructured, p externalPolicy, results []Result) ([]Result, error) {
	bySubject := map[string]bool{}
	for _, r := range results {
		bySubject[r.Namespace+"/"+r.Name] = true
	}
	wanted := map[string]bool{}
	var conflicts []string
	for _, r := range p.Resources {
		key := r.DataSet.Namespace + "/" + r.DataSet.Name
		result := Result{Namespace: r.DataSet.Namespace, Name: r.DataSet.Name, Policy: policy.GetName()}
		if bySubject[key] {
			conflicts = append(conflicts, key)
			result.State = ExternalResourceConflict
			results = append(results, result)
			continue
		}
		wanted[key] = true
		state, err := c.observeResource(ctx, policy.GetName(), p.ProcedureRef, r.DataSet.Namespace, r.DataSet.Name, r.ResourceID, r.Tier)
		if err != nil {
			return results, err
		}
		result.State = state
		results = append(results, result)
	}
	err := c.listPlatform(ctx, sets, "", func(ds *unstructured.Unstructured) error {
		if ds.GetLabels()[LabelExternalPolicy] != policy.GetName() || ds.GetAnnotations()[AnnotationExternalPointResource] != "true" ||
			wanted[ds.GetNamespace()+"/"+ds.GetName()] || ds.GetDeletionTimestamp() != nil {
			return nil
		}
		err := c.Platform.Resource(sets).Namespace(ds.GetNamespace()).Delete(ctx, ds.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: ptr(ds.GetUID())}})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
	if err != nil {
		return results, err
	}
	return results, c.resourceConflict(ctx, policy, conflicts)
}

func ptr[T any](v T) *T { return &v }

// observeResource makes sure a resource's External DataSet exists and names the resource and its tier. A DataSet of
// that name that is not this policy's resource's is never taken over.
func (c Controller) observeResource(ctx context.Context, policy string, procedure Procedure, namespace, name, id, tier string) (string, error) {
	held, err := c.Platform.Resource(sets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		annotations := map[string]any{AnnotationExternalResource: id, AnnotationExternalPointResource: "true"}
		if tier != "" {
			annotations[AnnotationExternalTier] = tier
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
			"metadata": map[string]any{"name": name, "namespace": namespace, "labels": map[string]any{LabelExternalPolicy: policy}, "annotations": annotations},
			"spec":     map[string]any{"points": api.PointsExternal, "procedureRef": map[string]any{"kind": procedure.Kind, "name": procedure.Name}},
		}}
		_, err = c.Platform.Resource(sets).Namespace(namespace).Create(ctx, obj, metav1.CreateOptions{FieldManager: "yoink-enrollment"})
		return ExternalObserved, err
	}
	if err != nil {
		return "", err
	}
	spec, err := readRegistration(held)
	if err != nil {
		return "", err
	}
	if spec.Points != api.PointsExternal || held.GetLabels()[LabelExternalPolicy] != policy || held.GetAnnotations()[AnnotationExternalPointResource] != "true" || spec.SubjectRef.Name != "" {
		return "NameConflict", nil
	}
	return ExternalObserved, c.follow(ctx, held, id, tier, nil)
}

// resourceConflict records on the policy which of its resources name a DataSet a subject's store has. A policy that
// never had a conflict carries no condition.
func (c Controller) resourceConflict(ctx context.Context, policy *unstructured.Unstructured, conflicts []string) error {
	var status struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	_ = api.Decode(policy.Object, &status, "status")
	want := metav1.Condition{Type: ConditionResourceConflict, Status: metav1.ConditionFalse, Reason: "NoConflict", ObservedGeneration: policy.GetGeneration(),
		Message: "Every resource of the policy has a DataSet of its own."}
	if len(conflicts) > 0 {
		want.Status, want.Reason = metav1.ConditionTrue, "SubjectHasTheDataSet"
		want.Message = fmt.Sprintf("These resources name the DataSet a subject's store has, so they get none: %s.", strings.Join(conflicts, ", "))
	}
	held := meta.FindStatusCondition(status.Conditions, want.Type)
	if held == nil && len(conflicts) == 0 {
		return nil
	}
	if held != nil && held.Status == want.Status && held.Reason == want.Reason && held.Message == want.Message {
		return nil
	}
	meta.SetStatusCondition(&status.Conditions, want)
	copy := policy.DeepCopy()
	conditions := make([]any, 0, len(status.Conditions))
	for _, c := range status.Conditions {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&c)
		if err != nil {
			return err
		}
		conditions = append(conditions, m)
	}
	if err := unstructured.SetNestedSlice(copy.Object, conditions, "status", "conditions"); err != nil {
		return err
	}
	_, err := c.Platform.Resource(externalPolicies).UpdateStatus(ctx, copy, metav1.UpdateOptions{FieldManager: "yoink-enrollment"})
	return err
}

// observe makes sure a store's External DataSet exists and names the store's resource and the tier the store names,
// none when tier is "".
func (c Controller) observe(ctx context.Context, policy string, procedure Procedure, key subject, store *unstructured.Unstructured, suffix, id, tier string) (string, error) {
	name := key.Name + suffix
	// a store labelled for change tests has its External DataSet's restores prove its procedure's changes
	changeTest := store.GetLabels()[api.LabelChangeTest] == "true"
	held, err := c.Platform.Resource(sets).Namespace(key.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		annotations := map[string]any{AnnotationExternalResource: id, api.Key("enrolled-source-uid"): string(store.GetUID())}
		if tier != "" {
			annotations[AnnotationExternalTier] = tier
		}
		labels := map[string]any{LabelExternalPolicy: policy}
		if changeTest {
			labels[api.LabelChangeTest] = "true"
		}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
			"metadata": map[string]any{"name": name, "namespace": key.Namespace,
				"labels":      labels,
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
	return ExternalObserved, c.follow(ctx, held, id, tier, &changeTest)
}

// follow has an External DataSet name the resource and the tier its store or entry names now, and carry the store's
// change-test label when changeTest says whether it has one (nil, a resource entry's, leaves the label as it is).
func (c Controller) follow(ctx context.Context, held *unstructured.Unstructured, id, tier string, changeTest *bool) error {
	heldTier, hasTier := held.GetAnnotations()[AnnotationExternalTier]
	labelled := held.GetLabels()[api.LabelChangeTest] == "true"
	if held.GetAnnotations()[AnnotationExternalResource] == id && heldTier == tier && hasTier == (tier != "") && (changeTest == nil || *changeTest == labelled) {
		return nil
	}
	copy := held.DeepCopy()
	if changeTest != nil {
		labels := copy.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		if *changeTest {
			labels[api.LabelChangeTest] = "true"
		} else {
			delete(labels, api.LabelChangeTest)
		}
		copy.SetLabels(labels)
	}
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
	_, err := c.Platform.Resource(sets).Namespace(held.GetNamespace()).Update(ctx, copy, metav1.UpdateOptions{FieldManager: "yoink-enrollment"})
	return err
}
