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
		Procedure: Procedure{Kind: spec.ProcedureRef.Kind, Name: spec.ProcedureRef.Name}, BesideAllowed: modes.Beside, IntoTargets: modes.Into, ResourceAttributes: authorizationv1.ResourceAttributes{Namespace: m.SubjectNamespace, Verb: "update", Group: m.Resource.Group, Version: m.Resource.Version, Resource: m.Resource.Resource, Name: m.Name}}, nil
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
