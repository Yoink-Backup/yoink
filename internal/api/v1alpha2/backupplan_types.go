package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Where a tier's points lie: the copy the worker writes at the cluster's capture site, the copies the copier makes of
// it at other sites, each in a store class of its site, the sites the records are copied to, and how many independent
// failure domains must hold a point. A BackupTier names its plan.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupplans,singular=backupplan
type BackupPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Where the tier's points lie: the copies at the capture site and at other sites, the sites the records are
	// copied to, and how many independent failure domains must hold a point.
	// +required
	Spec BackupPlanSpec `json:"spec"`
}

// BackupPlanList is a list of BackupPlan objects.
//
// +kubebuilder:object:root=true
type BackupPlanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupPlan `json:"items"`
}

// ---
// BackupPlanSpec is a part of the BackupPlan schema.
// +kubebuilder:validation:XValidation:rule=`self.copies.all(c, c.name != 'capture' && self.copies.filter(d, d.name == c.name).size() == 1)`,message=`Give each copy a unique name. The name capture is reserved.`
// +kubebuilder:validation:XValidation:rule=`self.copies.all(c, self.copies.filter(d, d.siteRef == c.siteRef && d.storeClass == c.storeClass).size() == 1)`,message=`List each payload site and store class destination once.`
// +kubebuilder:validation:XValidation:rule=`self.copies.all(i, c, c.from == ['capture'] || c.from.all(p, self.copies.exists(j, d, j < i && d.name == p)))`,message=`A copy must read from capture alone or from earlier named copies in this plan.`
// +kubebuilder:validation:XValidation:rule=`self.copies.filter(c, c.from == ['capture']).size() == 1`,message=`Exactly one copy reads from capture, the one the worker writes at the cluster's capture site.`
// +kubebuilder:validation:XValidation:rule=`self.requiredIndependentDomains <= self.copies.filter(c, self.copies.filter(d, d.siteRef == c.siteRef)[0].name == c.name).size()`,message=`Provide at least one distinct payload site per required failure domain.`
type BackupPlanSpec struct {
	// The point's copies: exactly one reads from capture, every other from earlier copies of the plan.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +required
	Copies []BackupPlanCopy `json:"copies,omitempty"`
	// The sites and store classes the restore records are copied to.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=siteRef
	// +listMapKey=storeClass
	// +required
	RecordCopies []BackupPlanRecordCopy `json:"recordCopies,omitempty"`
	// Where a person may preserve a point of the plan beyond its retention (Preservation), by class. The store of a class
	// must lock longer than the tier retains any copy, and no copy or record of a plan may use its bucket.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	Preservation []BackupPlanPreservation `json:"preservation,omitempty"`
	// How many failure domains (a BackupSite's failureDomain) must hold a complete copy of each point.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +required
	RequiredIndependentDomains int `json:"requiredIndependentDomains,omitempty"`
}

// ---
// BackupPlanCopy is a part of the BackupPlan schema.
type BackupPlanCopy struct {
	// Where the copier reads the copy from, in order of preference: capture, or the names of earlier copies.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +kubebuilder:validation:XValidation:rule=`self.all(p, self.indexOf(p) == self.lastIndexOf(p))`,message=`List each preferred source once.`
	// +required
	From []DNSLabel `json:"from,omitempty"`
	// The copy's name, unique in the plan; capture is reserved.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// The BackupSite the copy lies at.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
	// The store class of the site, which the site maps to a BackupStore.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	StoreClass string `json:"storeClass,omitempty"`
}

// ---
// BackupPlanPreservation is a preservation class of a plan.
type BackupPlanPreservation struct {
	// The class's name, which a Preservation names.
	// +required
	Name DNSLabel `json:"name,omitempty"`
	// The BackupSite whose store keeps the preserved points.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
	// The store class of that site that holds them, points and the objects they reference alike.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	StoreClass string `json:"storeClass,omitempty"`
}

// ---
// DNSLabel is a part of the BackupPlan schema.
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=63
type DNSLabel string

// ---
// BackupPlanRecordCopy is a part of the BackupPlan schema.
type BackupPlanRecordCopy struct {
	// The BackupSite the records are copied to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
	// The store class of that site that holds them.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	StoreClass string `json:"storeClass,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupPlan{}, &BackupPlanList{})
}
