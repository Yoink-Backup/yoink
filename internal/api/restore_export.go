package api

import (
	"errors"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

var sealedPointID = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

// ValidRecoveryPointID reports whether id identifies an exact signed point or set payload.
func ValidRecoveryPointID(id string) bool { return sealedPointID.MatchString(id) }

// StoredRestore holds the fields needed to select a registered DataSet's recovery point offline.
type StoredRestore struct {
	metav1.TypeMeta `json:",inline"`
	Metadata        struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		UID       string `json:"uid"`
	} `json:"metadata"`
	Spec struct {
		Mode       string `json:"mode"`
		DataSetRef struct {
			Name string `json:"name"`
		} `json:"dataSetRef"`
		RecoveryPointRef struct {
			ID string `json:"id"`
		} `json:"recoveryPointRef"`
		Authorization RestoreAuthorization `json:"authorization"`
	} `json:"spec"`
}

// RestoreAuthorization is what the restore reviewer stamps on a procedure Restore it admits: the data set's identity
// (the cluster, and the store the DataSet protects in the Restore's namespace), which a point must share to restore,
// the registration it found then and who asked. The registration (DataSet and subject UID and generation) is a record
// of the DataSet the Restore was admitted under; a point of an earlier registration of the same identity restores too.
type RestoreAuthorization struct {
	Cluster           string   `json:"cluster"`
	Store             StoreRef `json:"store"`
	DataSetUID        string   `json:"dataSetUID"`
	DataSetGeneration int64    `json:"dataSetGeneration"`
	SubjectUID        string   `json:"subjectUID"`
	RequestedBy       string   `json:"requestedBy"`
	RequesterUID      string   `json:"requesterUID,omitempty"`
	// Target and TargetUID are the existing store a Restore in mode into writes into, in the Restore's namespace, as the
	// reviewer found it; the coordinator writes into that object only.
	Target    StoreRef `json:"target,omitzero"`
	TargetUID string   `json:"targetUID,omitempty"`
}

// StoreRef names the store a DataSet protects, in the DataSet's namespace.
type StoreRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// Validate checks the request shape. Independent signed history and recovery data establish point membership and content.
func (r StoredRestore) Validate() error {
	if r.Kind != "Restore" || !savedVersion(r.APIVersion) || len(validation.IsDNS1123Label(r.Metadata.Namespace)) != 0 || len(validation.IsDNS1123Subdomain(r.Metadata.Name)) != 0 || r.Metadata.UID == "" {
		return errors.New("expected a stored Kubernetes Restore")
	}
	if (r.Spec.Mode != ModeDrill && r.Spec.Mode != ModeBeside) || !ValidRecoveryPointID(r.Spec.RecoveryPointRef.ID) {
		return errors.New("expected an isolated Restore with a sealed point ID")
	}
	a := r.Spec.Authorization
	if a.Cluster == "" || len(validation.IsDNS1123Subdomain(r.Spec.DataSetRef.Name)) != 0 || a.DataSetUID == "" || a.DataSetGeneration < 1 || a.SubjectUID == "" || a.RequestedBy == "" {
		return errors.New("stored Restore has no original source binding")
	}
	return nil
}

// savedVersion reports whether apiVersion is a saved request's: it names the group and version of the release it was
// exported from, and earlier releases exported v1alpha1, so any group's v1alpha1 or present version is one.
func savedVersion(apiVersion string) bool {
	group, version, ok := strings.Cut(apiVersion, "/")
	return ok && group != "" && (version == Version || version == "v1alpha1")
}

// ExportRestore projects an object from the canonical Restore collection, excluding annotations, status and free text.
func ExportRestore(o *unstructured.Unstructured) (StoredRestore, error) {
	var r StoredRestore
	r.APIVersion, r.Kind = Restores.GroupVersion().String(), "Restore"
	r.Metadata.Namespace, r.Metadata.Name, r.Metadata.UID = o.GetNamespace(), o.GetName(), string(o.GetUID())
	if err := Decode(o.Object, &r.Spec, "spec"); err != nil {
		return r, err
	}
	return r, r.Validate()
}
