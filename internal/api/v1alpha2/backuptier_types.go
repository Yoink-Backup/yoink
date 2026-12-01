package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupTier is a part of the BackupTier schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backuptiers,singular=backuptier
type BackupTier struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupTierSpec `json:"spec"`
}

// BackupTierList is a list of BackupTier objects.
//
// +kubebuilder:object:root=true
type BackupTierList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupTier `json:"items"`
}

// ---
// BackupTierSpec is a part of the BackupTier schema.
type BackupTierSpec struct {
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +required
	CaptureEvery string `json:"captureEvery,omitempty"`
	// How the seal compresses the tier's points: zstd at level 3 for every DataSet when unset.
	// +optional
	Compression *BackupTierCompression `json:"compression,omitempty"`
	// The restore tests of the external points of the tier's stores: the points someone else makes of them, such as
	// a provider's snapshots, which an ExternalPointPolicy lists. Each rule restores a point as a copy at its maker,
	// reads it and removes it again. A store without a tier gets none: its external points are observed only.
	// +optional
	ExternalPoints *BackupTierExternalPoints `json:"externalPoints,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	PlanRef string `json:"planRef,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=through
	// +optional
	RequiredDomainsByAge []BackupTierRequiredDomainsByAgeItem `json:"requiredDomainsByAge,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	RestoreTests []BackupTierRestoreTest `json:"restoreTests,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	RetentionRef string `json:"retentionRef,omitempty"`
}

// ---
// BackupTierRequiredDomainsByAgeItem is a part of the BackupTier schema.
type BackupTierRequiredDomainsByAgeItem struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +required
	Min int `json:"min,omitempty"`
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(h|d|y)$`
	// +required
	Through string `json:"through,omitempty"`
}

// ---
// BackupTierRestoreTest is a part of the BackupTier schema.
type BackupTierRestoreTest struct {
	// +kubebuilder:validation:Enum="onlineOnly"
	// +required
	Copies string `json:"copies,omitempty"`
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +required
	Every string `json:"every,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	// +required
	Select []BackupTierRestoreTestSelectItem `json:"select,omitempty"`
}

// ---
// BackupTierRestoreTestSelectItem is a part of the BackupTier schema.
// +kubebuilder:validation:Enum="latest";"oldest"
type BackupTierRestoreTestSelectItem string

func init() {
	knownTypes = append(knownTypes, &BackupTier{}, &BackupTierList{})
}

// BackupTierExternalPoints is what a tier says of its stores' external points.
type BackupTierExternalPoints struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	RestoreTests []BackupTierRestoreTest `json:"restoreTests,omitempty"`
}
