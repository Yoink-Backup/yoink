package enrollment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

type subject struct {
	Namespace  string `json:"namespace"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}
type registration struct {
	SubjectRef   subject            `json:"subjectRef"`
	ProcedureRef Procedure          `json:"procedureRef"`
	Inputs       map[string]subject `json:"inputs"`
	Points       string             `json:"points"`
}

// Result reports registration and coverage. Eligibility alone never authorizes a backup job.
type Result struct {
	Namespace         string `json:"namespace"`
	Name              string `json:"name"`
	State             string `json:"state"`
	SubjectAPIVersion string `json:"subjectAPIVersion"`
	SubjectKind       string `json:"subjectKind"`
	SubjectName       string `json:"subjectName"`
	Policy            string `json:"policy,omitempty"`
	Tier              string `json:"tier,omitempty"`
	// dataSet names the DataSet that names the subject, empty when it has none.
	dataSet string
}

func registrationResult(key subject, name, state string, chosen *Match) Result {
	result := Result{Namespace: key.Namespace, Name: name, State: state, SubjectAPIVersion: key.APIVersion, SubjectKind: key.Kind, SubjectName: key.Name}
	if chosen != nil {
		result.Policy = chosen.Policy
		result.Tier = chosen.Tier
	}
	return result
}

func ref(m Match) subject { return subject{m.Namespace, m.APIVersion, m.Kind, m.Name} }

var errSubjectType = errors.New("procedure does not accept the subject type")

// errInvalidProcedure is a procedure whose declarations the platform cannot run: a failure class its catalog does not
// let a procedure declare, a pattern that does not compile, a beside that is neither allowed nor refused, or an
// into without its target types.
var errInvalidProcedure = errors.New("the procedure declares what the platform cannot run")

// procedure returns the inputs the match's procedure accepts and the restore modes it allows besides mode `drill`.
func (c Controller) procedure(ctx context.Context, m Match) (map[string]subject, restoreModes, error) {
	gvr := schema.GroupVersionResource{Group: api.Group, Version: "v1alpha2", Resource: "clusterbackupprocedures"}
	namespace := ""
	if m.Procedure.Kind == "BackupProcedure" {
		gvr.Resource = "backupprocedures"
		namespace = m.Namespace
	}
	obj, err := c.readProcedure(ctx, gvr, namespace, m.Procedure.Name)
	if err != nil {
		return nil, restoreModes{}, err
	}
	if obj.GetDeletionTimestamp() != nil {
		return nil, restoreModes{}, errors.New("the selected procedure is being deleted")
	}
	return acceptedInputs(obj, m.APIVersion, m.Kind)
}

// readProcedure gets a procedure, once per Coverage, which asks for one of every subject.
func (c Controller) readProcedure(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	get := func() (*unstructured.Unstructured, error) {
		return c.Platform.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	}
	if c.partial == nil {
		return get()
	}
	key := gvr.Resource + "/" + namespace + "/" + name
	read, ok := c.partial.procedures[key]
	if !ok {
		read.obj, read.err = get()
		c.partial.procedures[key] = read
	}
	return read.obj, read.err
}

// acceptedInputs returns the inputs the procedure accepts for a subject of the API version and kind, and the restore
// modes it allows besides mode `drill`.
func acceptedInputs(obj *unstructured.Unstructured, apiVersion, kind string) (map[string]subject, restoreModes, error) {
	var spec struct {
		SubjectTypes []subject          `json:"subjectTypes"`
		InputTypes   map[string]subject `json:"inputTypes"`
		Actions      api.Actions[struct {
			Failures []failure.Declared `json:"failures"`
		}] `json:"actions"`
	}
	if err := api.Decode(obj.Object, &spec, "spec"); err != nil {
		return nil, restoreModes{}, err
	}
	for _, actions := range spec.Actions {
		for _, a := range actions {
			if err := failure.CheckDeclared(a.Failures); err != nil {
				return nil, restoreModes{}, fmt.Errorf("%w: %w", errInvalidProcedure, err)
			}
		}
	}
	modes, err := modesOf(obj)
	if err != nil {
		return nil, restoreModes{}, fmt.Errorf("%w: %w", errInvalidProcedure, err)
	}
	for _, item := range spec.SubjectTypes {
		if item.APIVersion == apiVersion && item.Kind == kind {
			return spec.InputTypes, modes, nil
		}
	}
	return nil, restoreModes{}, errSubjectType
}

func readRegistration(obj *unstructured.Unstructured) (registration, error) {
	var spec registration
	err := api.Decode(obj.Object, &spec, "spec")
	spec.SubjectRef.Namespace = obj.GetNamespace()
	return spec, err
}

func (c Controller) qualify(ctx context.Context, m Match, obj *unstructured.Unstructured) (string, error) {
	state, _, err := c.qualifyProcedure(ctx, m, obj)
	return state, err
}

// qualifyProcedure is qualify that also reports the restore modes the procedure allows besides mode `drill`.
func (c Controller) qualifyProcedure(ctx context.Context, m Match, obj *unstructured.Unstructured) (string, restoreModes, error) {
	if m.Mode == "invalidAnnotation" {
		return "InvalidAnnotation", restoreModes{}, nil
	}
	if m.Mode == "disabled" {
		return "Disabled", restoreModes{}, nil
	}
	if m.Mode == modeUnreadNamespace {
		return StateUnknown, restoreModes{}, nil
	}
	if m.Mode == "explicitDataSet" && (obj == nil || obj.GetAnnotations()[api.Key("enrolled-source-uid")] != "") {
		return "ExplicitDataSetRequired", restoreModes{}, nil
	}
	inputs, modes, err := c.procedure(ctx, m)
	if apierrors.IsNotFound(err) {
		return "MissingProcedure", restoreModes{}, nil
	}
	if errors.Is(err, errSubjectType) {
		return "SubjectTypeMismatch", restoreModes{}, nil
	}
	if errors.Is(err, errInvalidProcedure) {
		return "InvalidProcedure", restoreModes{}, nil
	}
	if c.partial.refused(err, "You may not get "+m.Procedure.Kind+" "+m.Procedure.Name+", so the state of its subjects is not known.") {
		if obj == nil {
			return StateUnregistered, restoreModes{}, nil
		}
		return StateUnknown, restoreModes{}, nil
	}
	if err != nil {
		return "", restoreModes{}, err
	}
	if obj == nil {
		if len(inputs) > 0 {
			return "InputsRequired", restoreModes{}, nil
		}
		return "Registered", modes, nil
	}
	spec, err := readRegistration(obj)
	if err != nil {
		return "", restoreModes{}, err
	}
	if spec.ProcedureRef.Kind != m.Procedure.Kind || spec.ProcedureRef.Name != m.Procedure.Name {
		return "ProcedureMismatch", restoreModes{}, nil
	}
	if !matchesInputs(inputs, spec.Inputs) {
		return "InputMismatch", restoreModes{}, nil
	}
	return "Registered", modes, nil
}

func matchesInputs(expected, actual map[string]subject) bool {
	if len(expected) != len(actual) {
		return false
	}
	for name, want := range expected {
		got, ok := actual[name]
		if !ok || got.Name == "" || got.Kind != want.Kind || got.APIVersion != want.APIVersion {
			return false
		}
	}
	return true
}

func (c Controller) create(ctx context.Context, m Match) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": sets.GroupVersion().String(), "kind": "DataSet",
		"metadata": map[string]any{"name": m.Name, "namespace": m.Namespace, "annotations": map[string]any{api.Key("enrolled-source-uid"): string(m.UID)}},
		"spec": map[string]any{"subjectRef": map[string]any{"apiVersion": m.APIVersion, "kind": m.Kind, "name": m.Name},
			"procedureRef": map[string]any{"kind": m.Procedure.Kind, "name": m.Procedure.Name}},
	}}
	obj.SetOwnerReferences(subjectOwner(m))
	return c.Platform.Resource(sets).Namespace(m.Namespace).Create(ctx, obj, metav1.CreateOptions{FieldManager: "yoink-enrollment"})
}

// subjectOwner makes the DataSet enrollment registers its subject's child, so Argo CD shows it under the subject and
// deleting the subject removes the DataSet and its runs. An owner is of the same namespace only.
func subjectOwner(m Match) []metav1.OwnerReference {
	if m.SubjectNamespace != m.Namespace {
		return nil
	}
	yes := true
	return []metav1.OwnerReference{{APIVersion: m.APIVersion, Kind: m.Kind, Name: m.Name, UID: m.UID, Controller: &yes}}
}

// adopt gives a DataSet enrollment made before it named owners its subject as its owner. A DataSet a chart declares
// carries no enrolled-source-uid and stays Argo CD's.
func (c Controller) adopt(ctx context.Context, obj *unstructured.Unstructured, m Match) error {
	want := subjectOwner(m)
	if obj.GetAnnotations()[api.Key("enrolled-source-uid")] != string(m.UID) || len(want) == 0 || len(obj.GetOwnerReferences()) != 0 {
		return nil
	}
	copy := obj.DeepCopy()
	copy.SetOwnerReferences(want)
	saved, err := c.Platform.Resource(sets).Namespace(obj.GetNamespace()).Update(ctx, copy, metav1.UpdateOptions{FieldManager: "yoink-enrollment"})
	if err == nil {
		obj.Object = saved.Object
	}
	return err
}

func (c Controller) status(ctx context.Context, obj *unstructured.Unstructured, state string, m *Match) error {
	params := map[string]any{"state": state, "observedGeneration": obj.GetGeneration()}
	previous, _, err := unstructured.NestedMap(obj.Object, "status", "enrollment")
	if err != nil {
		return err
	}
	if uid, ok := previous["subjectUID"]; ok {
		params["subjectUID"] = uid
	}
	if m != nil {
		params["policy"] = m.Policy
		if state == "Registered" {
			params["tier"] = m.Tier
			params["subjectUID"] = string(m.UID)
			if m.BindingRef != "" {
				params["bindingRef"] = m.BindingRef
			}
		}
	}
	if reflect.DeepEqual(previous, params) {
		return nil
	}
	copy := obj.DeepCopy()
	if err := unstructured.SetNestedMap(copy.Object, params, "status", "enrollment"); err != nil {
		return err
	}
	saved, err := c.Platform.Resource(sets).Namespace(obj.GetNamespace()).UpdateStatus(ctx, copy, metav1.UpdateOptions{FieldManager: "yoink-enrollment"})
	if err != nil {
		return err
	}
	stored, _, err := unstructured.NestedMap(saved.Object, "status", "enrollment")
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(stored, params) {
		return fmt.Errorf("the served DataSet schema does not preserve enrollment status")
	}
	return nil
}

// Reconcile creates missing automatic registrations and updates only the enrollment status of bound DataSets.
// Policy changes, opt-outs, and discovery failures never delete a registration or a retained recovery point.
func (c Controller) Reconcile(ctx context.Context) ([]Result, error) {
	inv, err := c.Inspect(ctx)
	if err != nil {
		return nil, err
	}
	return c.registrations(ctx, inv, sets, false)
}

func (c Controller) registrations(ctx context.Context, inv Inventory, readSets schema.GroupVersionResource, preview bool) ([]Result, error) {
	byRef := map[subject][]Match{}
	for _, matches := range inv.Subjects {
		for _, m := range matches {
			byRef[ref(m)] = matches
		}
	}
	byName := map[string]bool{}
	observed := map[subject]bool{} // subjects with an External DataSet: someone else's points of them are observed
	bySubject := map[subject][]*unstructured.Unstructured{}
	within := ""
	if c.partial != nil {
		within = c.partial.namespace
	}
	err := c.listPlatform(ctx, readSets, within, func(obj *unstructured.Unstructured) error {
		byName[obj.GetNamespace()+"/"+obj.GetName()] = true
		spec, err := readRegistration(obj)
		if err != nil {
			return err
		}
		// an External DataSet registers no protection: its subject's registration is its Sealed DataSet's alone
		if spec.ProcedureRef.Kind != "" && spec.Points != api.PointsExternal {
			key := spec.SubjectRef
			bySubject[key] = append(bySubject[key], obj)
		} else if spec.ProcedureRef.Kind != "" {
			observed[spec.SubjectRef] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var results []Result
	for key, objects := range bySubject {
		matches := byRef[key]
		delete(byRef, key)
		// a kind the caller may not list says nothing of its DataSets
		if len(matches) == 0 && c.partial != nil && c.partial.unlisted[key.APIVersion+" "+key.Kind] {
			continue
		}
		for _, obj := range objects {
			state := "Unmatched"
			if slices.Contains(inv.Unserved, key.APIVersion+" "+key.Kind) {
				state = "APIUnavailable"
			}
			var chosen *Match
			switch {
			case len(matches) > 1 || len(objects) > 1:
				state = "Ambiguous"
			case len(matches) == 1:
				m := matches[0]
				chosen = &m
				uid, _, err := unstructured.NestedString(obj.Object, "status", "enrollment", "subjectUID")
				if err != nil {
					return results, err
				}
				original := obj.GetAnnotations()[api.Key("enrolled-source-uid")]
				if (uid != "" && uid != string(m.UID)) || (original != "" && original != string(m.UID)) {
					state = "SubjectReplaced"
				} else {
					state, err = c.qualify(ctx, m, obj)
					if err != nil {
						return results, err
					}
				}
			}
			if !preview {
				if state == "Registered" {
					if err := c.adopt(ctx, obj, *chosen); err != nil {
						return results, err
					}
				}
				if err := c.status(ctx, obj, state, chosen); err != nil {
					return results, err
				}
			}
			result := registrationResult(key, obj.GetName(), state, chosen)
			result.dataSet = obj.GetName()
			results = append(results, result)
		}
	}
	var refused map[string]bool // read once, when the first subject would newly register
	// Determine all candidate name collisions before creating anything. API order cannot choose between two subjects.
	names := map[string]int{}
	for key := range byRef {
		names[key.Namespace+"/"+key.Name]++
	}
	keys := slices.Collect(maps.Keys(byRef))
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.APIVersion != b.APIVersion {
			return a.APIVersion < b.APIVersion
		}
		return a.Kind < b.Kind
	})
	for _, key := range keys {
		matches := byRef[key]
		m := matches[0]
		state := "Ambiguous"
		var chosen *Match
		if len(matches) == 1 {
			chosen = &m
			state, err = c.qualify(ctx, m, nil)
			if err != nil {
				return results, err
			}
			if state == "Registered" {
				id := key.Namespace + "/" + key.Name
				if refused == nil && names[id] == 1 && !byName[id] {
					if refused, err = c.refusedNamespaces(ctx); err != nil {
						return results, err
					}
				}
				if names[id] != 1 || byName[id] {
					state = "NameConflict"
				} else if refused[""] || refused[key.Namespace] {
					// an exceeded quota that refuses takes no new data set; the registered ones stay as they are
					state = StorageQuotaExceeded
				} else if preview {
					state = "WouldRegister"
				} else {
					obj, err := c.create(ctx, m)
					if err != nil {
						return results, err
					}
					if err := c.status(ctx, obj, state, &m); err != nil {
						return results, err
					}
				}
			}
		}
		if state == "Disabled" && observed[key] {
			// opted out of the platform's backups, yet not unseen: its provider's points are observed, which is no
			// protection the platform makes and never counts as Registered
			state = ObservedOnly
		}
		results = append(results, registrationResult(key, key.Name, state, chosen))
	}
	return results, nil
}

// ObservedOnly is the state of a subject that is opted out of the platform's backups (Disabled) and has an External
// DataSet: the points someone else makes of it are observed, and the platform holds no backup of it.
const ObservedOnly = "ObservedOnly"

// modeUnreadNamespace is a Match whose namespace's annotations a Coverage may not read.
const modeUnreadNamespace = "unreadNamespace"

// StorageQuotaExceeded is the state of a subject that would be registered but for a storage quota: a BackupQuota of
// its namespace or of the cluster is exceeded and its enforcement is Refuse, so no new data set is enrolled there
// until the quota has room again. No DataSet is made for it; the quota's status names the scope that refuses.
const StorageQuotaExceeded = "StorageQuotaExceeded"

// refusedNamespaces are the namespaces whose BackupQuota refuses new data sets now, as the coordinator records it in
// the quotas' status; the key "" stands for the whole cluster.
func (c Controller) refusedNamespaces(ctx context.Context) (map[string]bool, error) {
	list, err := c.Platform.Resource(api.BackupQuotas).List(ctx, metav1.ListOptions{})
	if c.partial.refused(err, "You may not list BackupQuotas, so a store a quota refuses shows as WouldRegister.") {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list BackupQuotas: %w", err)
	}
	out := map[string]bool{}
	for _, q := range list.Items {
		scopes, _, _ := unstructured.NestedSlice(q.Object, "status", "scopes")
		for _, raw := range scopes {
			scope, ok := raw.(map[string]any)
			if refusing, _ := scope["refusing"].(bool); ok && refusing {
				namespace, _ := scope["namespace"].(string)
				out[namespace] = true
			}
		}
	}
	return out, nil
}
