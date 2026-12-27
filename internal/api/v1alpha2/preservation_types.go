package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// One recovery point kept longer than its retention: the copier writes a second, complete copy of the point into a
// preservation class of its plan (BackupPlan spec.preservation), whose store locks it from that write. A person creates
// it, with yoink preserve. It cannot be undone: the copy stays locked until status.until, and deleting the object
// deletes no data.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=preservations,singular=preservation
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Data set",type=string,JSONPath=`.spec.dataSetRef.name`
// +kubebuilder:printcolumn:name="Class",type=string,JSONPath=`.spec.class`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Until",type=string,JSONPath=`.status.until`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Preservation struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The request: the point, the class that keeps it, who asked for it and why.
	// +required
	Spec PreservationSpec `json:"spec"`
	// What the copier records of the copy: its phase, where it lies and until when it is locked.
	// +optional
	Status *PreservationStatus `json:"status,omitempty"`
}

// PreservationList is a list of Preservation objects.
//
// +kubebuilder:object:root=true
type PreservationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []Preservation `json:"items"`
}

// ---
// PreservationSpec is a part of the Preservation schema.
// +kubebuilder:validation:XValidation:rule=`self == oldSelf`,message=`A preservation's request does not change once it is made.`
type PreservationSpec struct {
	// The DataSet of this namespace whose point is preserved. The DataSet need not exist any more.
	// +required
	DataSetRef PreservationDataSetRef `json:"dataSetRef"`
	// The point's ID, the SHA-256 of its manifest (sha256:<hex>).
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Point string `json:"point,omitempty"`
	// The preservation class of the point's plan (BackupPlan spec.preservation) that keeps the copy.
	// +required
	Class DNSLabel `json:"class,omitempty"`
	// Why the point is preserved, in the person's words. It is stored unencrypted beside the copy and cannot be removed
	// before the lock ends: no personal data and no secrets.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	Reason string `json:"reason,omitempty"`
	// The Kubernetes username of the person who asked, as the API server authenticated them; admission stamps it
	// (yoink-preservation-requester) and refuses another (yoink-preservations). Stored unencrypted beside the copy.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +required
	RequestedBy string `json:"requestedBy,omitempty"`
}

// The DataSet of this namespace whose point is preserved.
type PreservationDataSetRef struct {
	// The DataSet's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// PreservationStatus is a part of the Preservation schema.
type PreservationStatus struct {
	// Copying while the copier writes or checks the copy; Preserved once every object of the point lies in the
	// preservation store, locked in compliance mode for the class's days; NotPreserved when the copy was begun and cannot
	// be completed or is locked too short, so that what was written stays locked and is no promise; Refused when nothing
	// was written.
	// +kubebuilder:validation:Enum="Copying";"Preserved";"NotPreserved";"Refused"
	// +optional
	Phase string `json:"phase,omitempty"`
	// Why the copy is not Preserved, in the copier's words.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
	// The repository run that holds the point.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Run string `json:"run,omitempty"`
	// The bucket of the preservation store, as <region>/<bucket>.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Bucket string `json:"bucket,omitempty"`
	// Until when every object of the copy is locked: the earliest lock the copier read. Set only once Preserved.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Until string `json:"until,omitempty"`
	// How many objects the copy holds, and their bytes. Set only once Preserved.
	// +optional
	Objects int64 `json:"objects,omitempty"`
	// The bytes the copy holds.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`
	// Where the copier's check of the locks stands, so that a later pass resumes it.
	// +optional
	LockCheck *PreservationLockCheck `json:"lockCheck,omitempty"`
}

// Where the copier's check of the locks stands.
type PreservationLockCheck struct {
	// The last key, in order, whose lock was read and holds.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	Through string `json:"through,omitempty"`
	// The earliest lock read so far.
	// +kubebuilder:validation:Format=date-time
	// +optional
	Until string `json:"until,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &Preservation{}, &PreservationList{})
}
