package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupPlan is a part of the BackupPlan schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupplans,singular=backupplan
type BackupPlan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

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
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +required
	Copies []BackupPlanCopy `json:"copies,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=siteRef
	// +listMapKey=storeClass
	// +required
	RecordCopies []BackupPlanRecordCopy `json:"recordCopies,omitempty"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16
	// +required
	RequiredIndependentDomains int `json:"requiredIndependentDomains,omitempty"`
}

// ---
// BackupPlanCopy is a part of the BackupPlan schema.
type BackupPlanCopy struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=atomic
	// +kubebuilder:validation:XValidation:rule=`self.all(p, self.indexOf(p) == self.lastIndexOf(p))`,message=`List each preferred source once.`
	// +required
	From []DNSLabel `json:"from,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +required
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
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
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	SiteRef string `json:"siteRef,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	StoreClass string `json:"storeClass,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupPlan{}, &BackupPlanList{})
}
