package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// What an app operator chooses for a data set: how often it is backed up, the plan that places its points, the
// retention strategy that keeps them and the rules of its restore tests. An administrator defines the tiers; the
// annotation yoink-backup.org/tier or an enrollment policy names one.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backuptiers,singular=backuptier
type BackupTier struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// What the tier chooses: how often a data set is backed up, the plan that places its points, the retention
	// strategy that keeps them, their compression and the rules of its restore tests.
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
	// How often a point is taken: a number and m, h or d, such as 6h; the slots are counted from midnight UTC.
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
	// The BackupPlan that places the tier's points.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	PlanRef string `json:"planRef,omitempty"`
	// How many failure domains must hold a point up to an age. The program does not read it: the reader judges every
	// point against the plan's requiredIndependentDomains.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=map
	// +listMapKey=through
	// +optional
	RequiredDomainsByAge []BackupTierRequiredDomainsByAgeItem `json:"requiredDomainsByAge,omitempty"`
	// The scheduled restore tests: each rule restores the points it selects in mode drill every so often.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +required
	RestoreTests []BackupTierRestoreTest `json:"restoreTests,omitempty"`
	// The RetentionStrategy that keeps the tier's points.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	RetentionRef string `json:"retentionRef,omitempty"`
}

// ---
// BackupTierRequiredDomainsByAgeItem is a part of the BackupTier schema.
type BackupTierRequiredDomainsByAgeItem struct {
	// The fewest failure domains that hold the point.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +required
	Min int `json:"min,omitempty"`
	// The age up to which min holds.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(h|d|y)$`
	// +required
	Through string `json:"through,omitempty"`
}

// ---
// BackupTierRestoreTest is a part of the BackupTier schema.
type BackupTierRestoreTest struct {
	// onlineOnly: the test reads a copy at an online site.
	// +kubebuilder:validation:Enum="onlineOnly"
	// +required
	Copies string `json:"copies,omitempty"`
	// How often the rule runs: a number and m, h or d, such as 7d.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(m|h|d)$`
	// +required
	Every string `json:"every,omitempty"`
	// Which points each run restores: the latest, the oldest the repository surely still keeps for the test, a random
	// one of those, or several of these. A data set's tests of a tier that selects more than the latest run one after the
	// other, and selections that come to the same point are tested once.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=3
	// +listType=set
	// +required
	Select []BackupTierRestoreTestSelectItem `json:"select,omitempty"`
	// The BackupSite whose copy of the selected point the test reads, and no other copy: it waits for one that has not
	// arrived yet, and fails without it. The site holds one of the plan's copies, and the broker holds a read-only key
	// for it (chart values broker.testSites). Unset, the test reads the copy at the capture site.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SiteRef string `json:"siteRef,omitempty"`
}

// ---
// BackupTierRestoreTestSelectItem is a part of the BackupTier schema.
// +kubebuilder:validation:Enum="latest";"oldest";"random"
type BackupTierRestoreTestSelectItem string

func init() {
	knownTypes = append(knownTypes, &BackupTier{}, &BackupTierList{})
}

// BackupTierExternalPoints is what a tier says of its stores' external points.
type BackupTierExternalPoints struct {
	// The rules, as for the tier's own points. They name no siteRef: an external point lies at its maker's.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule=`self.all(r, !has(r.siteRef))`,message=`An external point lies at its maker's: its restore tests name no siteRef.`
	// +required
	RestoreTests []BackupTierRestoreTest `json:"restoreTests,omitempty"`
}
