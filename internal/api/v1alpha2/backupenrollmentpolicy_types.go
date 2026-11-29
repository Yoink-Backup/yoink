package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// BackupEnrollmentPolicy is a part of the BackupEnrollmentPolicy schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupenrollmentpolicies,singular=backupenrollmentpolicy
type BackupEnrollmentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec BackupEnrollmentPolicySpec `json:"spec"`
}

// BackupEnrollmentPolicyList is a list of BackupEnrollmentPolicy objects.
//
// +kubebuilder:object:root=true
type BackupEnrollmentPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []BackupEnrollmentPolicy `json:"items"`
}

// ---
// BackupEnrollmentPolicySpec is a part of the BackupEnrollmentPolicy schema.
// +kubebuilder:validation:XValidation:rule=`self.procedureRef.kind == 'ClusterBackupProcedure' ? !has(self.procedureRef.namespace) : has(self.procedureRef.namespace) && self.subjects.all(s, (has(s.namespace) && s.namespace in [self.procedureRef.namespace]) || (has(s.dataSetNamespace) && s.dataSetNamespace in [self.procedureRef.namespace]))`,message=`A namespaced procedure can enroll subjects only in its DataSet namespace.`
type BackupEnrollmentPolicySpec struct {
	// +required
	DefaultEnrollment BackupEnrollmentPolicyDefaultEnrollment `json:"defaultEnrollment"`
	// +optional
	InstanceAnnotation *BackupEnrollmentPolicyInstanceAnnotation `json:"instanceAnnotation,omitempty"`
	// +optional
	InstanceTierAnnotation *BackupEnrollmentPolicyInstanceTierAnnotation `json:"instanceTierAnnotation,omitempty"`
	// +optional
	NamespaceAnnotation *BackupEnrollmentPolicyInstanceAnnotation `json:"namespaceAnnotation,omitempty"`
	// +optional
	NamespaceTierAnnotation *BackupEnrollmentPolicyInstanceTierAnnotation `json:"namespaceTierAnnotation,omitempty"`
	// +required
	ProcedureRef BackupEnrollmentPolicyProcedureRef `json:"procedureRef"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +required
	Subjects []BackupEnrollmentPolicySubject `json:"subjects,omitempty"`
	// +required
	TierAssignment BackupEnrollmentPolicyTierAssignment `json:"tierAssignment"`
}

// ---
// BackupEnrollmentPolicyDefaultEnrollment is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyDefaultEnrollment struct {
	// +optional
	EnabledWhen *EnrollmentCondition `json:"enabledWhen,omitempty"`
	// +kubebuilder:validation:Enum="enabled";"disabled";"explicitDataSet"
	// +required
	Otherwise string `json:"otherwise,omitempty"`
}

// ---
// EnrollmentCondition is a part of the BackupEnrollmentPolicy schema.
type EnrollmentCondition struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=128
	// +listType=set
	// +required
	ClusterNameIn []ObjectName `json:"clusterNameIn,omitempty"`
}

// ---
// ObjectName is a part of the BackupEnrollmentPolicy schema.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=253
type ObjectName string

// ---
// BackupEnrollmentPolicyInstanceAnnotation is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyInstanceAnnotation struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	// +required
	Key string `json:"key,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	// +required
	Values []BackupEnrollmentPolicyInstanceAnnotationValue `json:"values,omitempty"`
}

// ---
// BackupEnrollmentPolicyInstanceAnnotationValue is a part of the BackupEnrollmentPolicy schema.
// +kubebuilder:validation:Enum="enabled";"disabled"
type BackupEnrollmentPolicyInstanceAnnotationValue string

// ---
// BackupEnrollmentPolicyInstanceTierAnnotation is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyInstanceTierAnnotation struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	// +required
	Key string `json:"key,omitempty"`
}

// ---
// BackupEnrollmentPolicyProcedureRef is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyProcedureRef struct {
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure"
	// +required
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ---
// BackupEnrollmentPolicySubject is a part of the BackupEnrollmentPolicy schema.
// +kubebuilder:validation:XValidation:rule=`has(self.scope) && self.scope == 'Cluster' ? has(self.dataSetNamespace) && !has(self.namespace) : !has(self.dataSetNamespace)`,message=`A cluster-scoped subject needs a DataSet namespace. Namespaced subjects use their own.`
type BackupEnrollmentPolicySubject struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BindingRef string `json:"bindingRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DataSetNamespace string `json:"dataSetNamespace,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// Kubernetes label selector applied to resource instances during discovery.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	LabelSelector string `json:"labelSelector,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name string `json:"name,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// +kubebuilder:validation:Enum="Namespaced";"Cluster"
	// +optional
	Scope string `json:"scope,omitempty"`
}

// ---
// BackupEnrollmentPolicyTierAssignment is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyTierAssignment struct {
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	ByCluster map[string]ObjectName `json:"byCluster,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Otherwise string `json:"otherwise,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupEnrollmentPolicy{}, &BackupEnrollmentPolicyList{})
}
