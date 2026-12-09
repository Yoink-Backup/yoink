package enrollment

import (
	"context"
	"errors"
	"fmt"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// RestoreSource includes the subject access check and the immutable source identities observed for this request.
type RestoreSource struct {
	authorizationv1.ResourceAttributes
	Cluster           string
	DataSetUID        types.UID
	DataSetGeneration int64
	SubjectUID        types.UID
	// Identity is what the DataSet protects, whichever registration it is: a point of its identity restores into it.
	Identity Identity
	// Procedure is the DataSet's procedure, and BesideAllowed whether it declares beside (Beside).
	Procedure     Procedure
	BesideAllowed bool
	// IntoTargets are the kinds of existing store the procedure restores into (IntoTargets).
	IntoTargets []StoreType
	// RecoverAllowed is whether the procedure declares recover (Recover): a chosen point overwrites the subject.
	RecoverAllowed bool
	// ChangeTestRecover is whether the DataSet opts into change tests that recover over its store
	// (api.LabelChangeTestRecover).
	ChangeTestRecover bool
	// External marks a DataSet of External points: its restore makes a copy at the points' maker, in a restore test or
	// beside the store, never into a store.
	External bool
}

// Identity is a data set's identity apart from its registration: the store of one API version, kind and name that a
// DataSet in one namespace of one cluster protects. A store and its DataSet deleted and recreated keep their identity,
// so the points of the earlier registration restore into the recreated store.
type Identity struct {
	Cluster    string `json:"cluster"`
	Namespace  string `json:"namespace"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

func (i Identity) String() string {
	return fmt.Sprintf("the store %s %s/%s of namespace %s in cluster %s", i.APIVersion, i.Kind, i.Name, i.Namespace, i.Cluster)
}

// Identity is the identity of the data set the catalog's point was taken of.
func (c CaptureCatalog) Identity() (Identity, error) {
	if c.DataSet == nil {
		return Identity{}, errors.New("the catalog holds no DataSet")
	}
	spec, err := readRegistration(c.DataSet)
	if err != nil {
		return Identity{}, err
	}
	s := spec.SubjectRef
	if c.Cluster == "" || s.Namespace == "" || s.APIVersion == "" || s.Kind == "" || s.Name == "" {
		return Identity{}, errors.New("the catalog names no complete store")
	}
	return Identity{Cluster: c.Cluster, Namespace: s.Namespace, APIVersion: s.APIVersion, Kind: s.Kind, Name: s.Name}, nil
}

// MissingStoreError is a restore of a data set whose store, or whose DataSet, does not exist: a point restores into
// its store only, so a client offers the restore once the store and its DataSet exist again.
type MissingStoreError struct {
	Namespace string
	// DataSet is set when the DataSet itself is missing, and then nothing names the store.
	DataSet    string
	Kind, Name string
}

func (e MissingStoreError) Error() string {
	if e.DataSet != "" {
		return fmt.Sprintf("the DataSet %s does not exist in %s; recreate its store to restore this point", e.DataSet, e.Namespace)
	}
	return fmt.Sprintf("the store %s/%s does not exist in %s; recreate it to restore this point", e.Kind, e.Name, e.Namespace)
}

// RestoreSubject resolves the actual subject on which to check a caller's update permission.
// It re-evaluates policy, annotations, procedure and subject identity under the current registration.
func (c Controller) RestoreSubject(ctx context.Context, namespace, name string) (RestoreSource, error) {
	return c.registeredSubject(ctx, namespace, name, nil)
}

func (c Controller) registeredSubject(ctx context.Context, namespace, name string, checkRegistration func(*unstructured.Unstructured, registration) error) (RestoreSource, error) {
	var attrs RestoreSource
	obj, err := c.Platform.Resource(sets).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return attrs, MissingStoreError{Namespace: namespace, DataSet: name}
	}
	if err != nil {
		return attrs, err
	}
	spec, err := readRegistration(obj)
	if err != nil {
		return attrs, err
	}
	if spec.SubjectRef.Name != "" {
		// a missing store says so before its DataSet's enrollment catches up with it
		if err := c.storeExists(ctx, spec.SubjectRef); err != nil {
			return attrs, err
		}
	}
	if spec.Points == api.PointsExternal {
		if checkRegistration != nil {
			return attrs, errors.New("a DataSet of External points is never captured")
		}
		return c.externalSubject(ctx, obj, spec)
	}
	var observed struct {
		Enrollment struct {
			State              string    `json:"state"`
			ObservedGeneration int64     `json:"observedGeneration"`
			SubjectUID         types.UID `json:"subjectUID"`
			Policy             string    `json:"policy"`
			Tier               string    `json:"tier"`
			BindingRef         string    `json:"bindingRef"`
		} `json:"enrollment"`
	}
	if err := api.Decode(obj.Object, &observed, "status"); err != nil {
		return attrs, err
	}
	status := observed.Enrollment
	if obj.GetDeletionTimestamp() != nil || spec.SubjectRef.Name == "" || spec.ProcedureRef.Name == "" ||
		status.State != "Registered" || status.SubjectUID == "" || status.ObservedGeneration != obj.GetGeneration() {
		return attrs, errors.New("a current registered procedure-bound DataSet is required")
	}
	if original := obj.GetAnnotations()[api.Key("enrolled-source-uid")]; original != "" && original != string(status.SubjectUID) {
		return attrs, errors.New("enrollment subject identity changed")
	}
	inventory, err := c.inspect(ctx, &spec.SubjectRef, nil)
	if err != nil {
		return attrs, err
	}
	matches := inventory.Subjects[status.SubjectUID]
	if len(matches) != 1 || len(inventory.Subjects) != 1 {
		return attrs, errors.New("subject is absent, replaced or ambiguously enrolled")
	}
	m := matches[0]
	if ref(m) != spec.SubjectRef || m.Policy != status.Policy || m.Tier != status.Tier || m.BindingRef != status.BindingRef {
		return attrs, errors.New("current enrollment differs from the DataSet")
	}
	state, modes, err := c.qualifyProcedure(ctx, m, obj)
	if err != nil {
		return attrs, err
	}
	if state != "Registered" {
		return attrs, errors.New("current policy or procedure does not authorize this registration")
	}
	if checkRegistration != nil {
		if err := checkRegistration(obj, spec); err != nil {
			return attrs, err
		}
	}
	// An additional explicit registration can be created before the next enrollment pass.
	current := false
	err = c.listPlatform(ctx, sets, namespace, func(peer *unstructured.Unstructured) error {
		if peer.GetName() == name {
			current = peer.GetUID() == obj.GetUID() && peer.GetResourceVersion() == obj.GetResourceVersion()
			return nil
		}
		registration, err := readRegistration(peer)
		if err != nil {
			return err
		}
		if registration.ProcedureRef.Name != "" && registration.Points != api.PointsExternal && registration.SubjectRef == spec.SubjectRef {
			return errors.New("multiple DataSets bind the restore subject")
		}
		return nil
	})
	if err != nil {
		return attrs, err
	}
	if !current {
		return attrs, errors.New("DataSet changed during restore authorization")
	}
	identity := Identity{Cluster: c.Cluster, Namespace: namespace, APIVersion: spec.SubjectRef.APIVersion, Kind: spec.SubjectRef.Kind, Name: spec.SubjectRef.Name}
	return RestoreSource{Cluster: c.Cluster, DataSetUID: obj.GetUID(), DataSetGeneration: obj.GetGeneration(), SubjectUID: m.UID, Identity: identity,
		Procedure: Procedure{Kind: spec.ProcedureRef.Kind, Name: spec.ProcedureRef.Name}, BesideAllowed: modes.Beside, IntoTargets: modes.Into, RecoverAllowed: modes.Recover, ChangeTestRecover: obj.GetLabels()[api.LabelChangeTestRecover] == "true", ResourceAttributes: authorizationv1.ResourceAttributes{Namespace: m.SubjectNamespace, Verb: "update", Group: m.Resource.Group, Version: m.Resource.Version, Resource: m.Resource.Resource, Name: m.Name}}, nil
}

// storeExists reports a MissingStoreError when the store a DataSet names is not served, absent or being deleted.
func (c Controller) storeExists(ctx context.Context, s subject) error {
	missing := MissingStoreError{Namespace: s.Namespace, Kind: s.Kind, Name: s.Name}
	gvr, namespaced, served, err := c.discoverKind(s.APIVersion, s.Kind)
	if err != nil {
		return err
	}
	if !served {
		return missing
	}
	scope := ""
	if namespaced {
		scope = s.Namespace
	}
	store, err := c.Metadata.Resource(gvr).Namespace(scope).Get(ctx, s.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && store.DeletionTimestamp != nil) {
		return missing
	}
	return err
}

// NotRestorableError is a restore of an External DataSet whose points can only be observed, and why.
type NotRestorableError struct{ Reason string }

func (e NotRestorableError) Error() string {
	return "the points of this data set are observed only: " + e.Reason
}

// externalSubject resolves the store of an External DataSet for a restore of one of its points. Such a DataSet is no
// registration: it restores when its ExternalPointPolicy names a restore credential and its procedure a restore
// action, and the store it was enrolled for is still the one it names.
func (c Controller) externalSubject(ctx context.Context, obj *unstructured.Unstructured, spec registration) (RestoreSource, error) {
	var attrs RestoreSource
	policy := obj.GetLabels()[LabelExternalPolicy]
	resource := spec.SubjectRef.Name == "" && obj.GetAnnotations()[AnnotationExternalPointResource] == "true"
	switch {
	case obj.GetDeletionTimestamp() != nil || (spec.SubjectRef.Name == "" && !resource):
		return attrs, errors.New("a current External DataSet of a store is required")
	case policy == "" || spec.ProcedureRef.Name == "":
		return attrs, NotRestorableError{"no ExternalPointPolicy lists them with a procedure"}
	case obj.GetAnnotations()[AnnotationExternalResource] == "":
		return attrs, NotRestorableError{"the store names no resource at the points' maker yet"}
	}
	held, err := c.Platform.Resource(externalPolicies).Get(ctx, policy, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return attrs, NotRestorableError{"the ExternalPointPolicy " + policy + " does not exist"}
	}
	if err != nil {
		return attrs, err
	}
	var declared struct {
		ProcedureRef Procedure `json:"procedureRef"`
		Credentials  struct {
			RestoreSecretRef *struct {
				Name string `json:"name"`
			} `json:"restoreSecretRef"`
		} `json:"credentials"`
	}
	if err := api.Decode(held.Object, &declared, "spec"); err != nil {
		return attrs, err
	}
	if declared.ProcedureRef != spec.ProcedureRef {
		return attrs, errors.New("the DataSet's procedure is not its policy's")
	}
	if declared.Credentials.RestoreSecretRef == nil || declared.Credentials.RestoreSecretRef.Name == "" {
		return attrs, NotRestorableError{"the ExternalPointPolicy " + policy + " names no restore credential (credentials.restoreSecretRef)"}
	}
	proc, err := c.Platform.Resource(sets.GroupVersion().WithResource("clusterbackupprocedures")).Get(ctx, spec.ProcedureRef.Name, metav1.GetOptions{})
	if err != nil {
		return attrs, err
	}
	if restore, _, _ := unstructured.NestedSlice(proc.Object, "spec", "actions", "restore"); len(restore) == 0 {
		return attrs, NotRestorableError{"the procedure " + spec.ProcedureRef.Name + " declares no restore action"}
	}
	if resource {
		// no Kubernetes object stands for a policy's resource: its DataSet does, for the right to restore it too
		identity := Identity{Cluster: c.Cluster, Namespace: obj.GetNamespace(), APIVersion: sets.GroupVersion().String(), Kind: "DataSet", Name: obj.GetName()}
		return RestoreSource{External: true, Cluster: c.Cluster, DataSetUID: obj.GetUID(), DataSetGeneration: obj.GetGeneration(), SubjectUID: obj.GetUID(), Identity: identity,
			Procedure: spec.ProcedureRef, BesideAllowed: true,
			ResourceAttributes: authorizationv1.ResourceAttributes{Namespace: obj.GetNamespace(), Verb: "update", Group: sets.Group, Version: sets.Version, Resource: sets.Resource, Name: obj.GetName()}}, nil
	}
	gvr, namespaced, served, err := c.discoverKind(spec.SubjectRef.APIVersion, spec.SubjectRef.Kind)
	if err != nil {
		return attrs, err
	}
	if !served {
		return attrs, MissingStoreError{Namespace: spec.SubjectRef.Namespace, Kind: spec.SubjectRef.Kind, Name: spec.SubjectRef.Name}
	}
	scope := ""
	if namespaced {
		scope = spec.SubjectRef.Namespace
	}
	store, err := c.Metadata.Resource(gvr).Namespace(scope).Get(ctx, spec.SubjectRef.Name, metav1.GetOptions{})
	if err != nil {
		return attrs, err
	}
	if original := obj.GetAnnotations()[api.Key("enrolled-source-uid")]; original != "" && original != string(store.GetUID()) {
		return attrs, errors.New("enrollment subject identity changed")
	}
	identity := Identity{Cluster: c.Cluster, Namespace: obj.GetNamespace(), APIVersion: spec.SubjectRef.APIVersion, Kind: spec.SubjectRef.Kind, Name: spec.SubjectRef.Name}
	return RestoreSource{External: true, Cluster: c.Cluster, DataSetUID: obj.GetUID(), DataSetGeneration: obj.GetGeneration(), SubjectUID: store.GetUID(), Identity: identity,
		Procedure: spec.ProcedureRef, BesideAllowed: true,
		ResourceAttributes: authorizationv1.ResourceAttributes{Namespace: scope, Verb: "update", Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Name: spec.SubjectRef.Name}}, nil
}
