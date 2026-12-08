package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// One site of the platform's object storage, its own failure domain unless it shares one: its store classes, each
// mapped to a BackupStore, and whether points read from it at once (online). A BackupPlan places its copies at sites.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupsites,singular=backupsite
type BackupSite struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// The site: its failure domain, how points are read from it, and the BackupStore each of its store classes maps
	// to.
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
	// online: the copier writes copies here and a restore reads them at once. asynchronousRecall: an archival site,
	// whose objects must be recalled before they are read, which no plan's copy may name.
	// +kubebuilder:validation:Enum="online";"asynchronousRecall"
	// +required
	Access string `json:"access,omitempty"`
	// An archival site's storage class for what must stay online (the manifests and catalogs); distinct from
	// storageClass.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +optional
	CatalogClass string `json:"catalogClass,omitempty"`
	// The failure domain the site belongs to: sites of one domain fail together, and a plan's
	// requiredIndependentDomains counts domains.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	FailureDomain string `json:"failureDomain,omitempty"`
	// An archival site's storage class for the points' parts.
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
