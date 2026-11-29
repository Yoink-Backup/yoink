package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupSite is a part of the BackupSite schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupsites,singular=backupsite
type BackupSite struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupSiteSpec `json:"spec"`
}

// BackupSiteList is a list of BackupSite objects.
//
// +kubebuilder:object:root=true
type BackupSiteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupSite `json:"items"`
}

// ---
// BackupSiteSpec is a part of the BackupSite schema.
// +kubebuilder:validation:XValidation:rule=`self.access == 'asynchronousRecall' ? has(self.storageClass) && has(self.catalogClass) && self.catalogClass != self.storageClass : true`,message=`An archival site requires distinct payload and online catalog storage classes.`
type BackupSiteSpec struct {
	// +kubebuilder:validation:Enum="online";"asynchronousRecall"
	// +required
	Access string `json:"access,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CatalogClass string `json:"catalogClass,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	FailureDomain string `json:"failureDomain,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	StorageClass string `json:"storageClass,omitempty"`
	// Admin-owned mapping of logical store classes to BackupStore names.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule=`self.all(k, size(k) > 0 && size(k) <= 128)`,message=`Each logical store class requires a name of at most 128 characters.`
	// +required
	Stores map[string]ObjectName `json:"stores,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupSite{}, &BackupSiteList{})
}
