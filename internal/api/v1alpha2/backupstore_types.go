package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupStore is a part of the BackupStore schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupstores,singular=backupstore
type BackupStore struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupStoreSpec `json:"spec"`
}

// BackupStoreList is a list of BackupStore objects.
//
// +kubebuilder:object:root=true
type BackupStoreList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupStore `json:"items"`
}

// ---
// BackupStoreSpec is a part of the BackupStore schema.
type BackupStoreSpec struct {
	// +required
	Access BackupStoreAccess `json:"access"`
	// +required
	Backend BackupStoreBackend `json:"backend"`
	// +required
	Disposal BackupStoreDisposal `json:"disposal"`
	// +required
	Immutability BackupStoreImmutability `json:"immutability"`
}

// ---
// BackupStoreAccess is a part of the BackupStore schema.
// +kubebuilder:validation:XValidation:rule=`self.writerBindingRef != self.verifierBindingRef && self.writerBindingRef != self.restoreBindingRef`,message=`Independent verification and recovery require bindings separate from the writer.`
type BackupStoreAccess struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	RestoreBindingRef string `json:"restoreBindingRef,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	VerifierBindingRef string `json:"verifierBindingRef,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	WriterBindingRef string `json:"writerBindingRef,omitempty"`
}

// ---
// BackupStoreBackend is a part of the BackupStore schema.
type BackupStoreBackend struct {
	// +kubebuilder:validation:Enum="path";"virtualHosted"
	// +optional
	Addressing string `json:"addressing,omitempty"`
	// +kubebuilder:validation:Enum="s3"
	// +required
	Driver string `json:"driver,omitempty"`
	// HTTPS origin for the generic S3 client. Bind and validate the endpoint when resolving the store.
	// +kubebuilder:validation:Pattern=`^https://([a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(:[0-9]{1,5})?$`
	// +kubebuilder:validation:MaxLength=512
	// +required
	Endpoint string `json:"endpoint,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	ProvisionedBucketRef string `json:"provisionedBucketRef,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Region string `json:"region,omitempty"`
}

// ---
// BackupStoreDisposal is a part of the BackupStore schema.
type BackupStoreDisposal struct {
	// +kubebuilder:validation:Enum=true
	// +required
	AfterLockExpiry bool `json:"afterLockExpiry,omitempty"`
	// +kubebuilder:validation:Enum="providerLifecycle"
	// +required
	Authority string `json:"authority,omitempty"`
}

// ---
// BackupStoreImmutability is a part of the BackupStore schema.
type BackupStoreImmutability struct {
	// +required
	BucketDefault BackupStoreImmutabilityBucketDefault `json:"bucketDefault"`
	// +kubebuilder:validation:Enum="OFF"
	// +required
	LegalHold string `json:"legalHold,omitempty"`
	// +kubebuilder:validation:Enum="s3ObjectLock"
	// +required
	Mechanism string `json:"mechanism,omitempty"`
	// +kubebuilder:validation:Enum="COMPLIANCE"
	// +required
	Mode string `json:"mode,omitempty"`
	// +kubebuilder:validation:Enum="EveryObjectVersion"
	// +required
	Verify string `json:"verify,omitempty"`
	// +kubebuilder:validation:Enum="Enabled"
	// +required
	Versioning string `json:"versioning,omitempty"`
}

// ---
// BackupStoreImmutabilityBucketDefault is a part of the BackupStore schema.
type BackupStoreImmutabilityBucketDefault struct {
	// +kubebuilder:validation:Minimum=1
	// +required
	Days int `json:"days,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupStore{}, &BackupStoreList{})
}
