package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// An administrator's rule that registers a DataSet for every subject it selects: the subjects (instances of a store
// kind), the procedure that backs them up, whether they are enrolled by default, which annotations may opt a subject
// or its namespace in or out, and the tier each gets. The enrollment reads every policy on each pass and records its
// decision in the DataSet's status.enrollment.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=backupenrollmentpolicies,singular=backupenrollmentpolicy
type BackupEnrollmentPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// Which subjects the policy registers, the procedure that backs them up, how a subject or its namespace opts in
	// or out, and the tier each gets.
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
	// Whether a selected subject without an enrollment annotation is enrolled: by the cluster's name, else otherwise.
	// +required
	DefaultEnrollment BackupEnrollmentPolicyDefaultEnrollment `json:"defaultEnrollment"`
	// The annotation on a subject that enrolls it (enabled) or not (disabled); it wins over the namespace's.
	// +optional
	InstanceAnnotation *BackupEnrollmentPolicyInstanceAnnotation `json:"instanceAnnotation,omitempty"`
	// The annotation on a subject whose value chooses its tier by a BackupTier's exact name; it wins over the
	// namespace's.
	// +optional
	InstanceTierAnnotation *BackupEnrollmentPolicyInstanceTierAnnotation `json:"instanceTierAnnotation,omitempty"`
	// The annotation on a subject's namespace that enrolls its subjects (enabled) or not (disabled).
	// +optional
	NamespaceAnnotation *BackupEnrollmentPolicyInstanceAnnotation `json:"namespaceAnnotation,omitempty"`
	// The annotation on a subject's namespace whose value chooses the tier of its subjects by a BackupTier's exact
	// name.
	// +optional
	NamespaceTierAnnotation *BackupEnrollmentPolicyInstanceTierAnnotation `json:"namespaceTierAnnotation,omitempty"`
	// The procedure that backs up every subject the policy registers.
	// +required
	ProcedureRef BackupEnrollmentPolicyProcedureRef `json:"procedureRef"`
	// The subjects the policy selects: instances of a store kind, found through the metadata API.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +required
	Subjects []BackupEnrollmentPolicySubject `json:"subjects,omitempty"`
	// The tier of a subject that no tier annotation names: the cluster's, else otherwise.
	// +required
	TierAssignment BackupEnrollmentPolicyTierAssignment `json:"tierAssignment"`
}

// ---
// BackupEnrollmentPolicyDefaultEnrollment is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyDefaultEnrollment struct {
	// Enrolls every selected subject without an annotation in the clusters it names.
	// +optional
	EnabledWhen *EnrollmentCondition `json:"enabledWhen,omitempty"`
	// The decision elsewhere: enabled registers the subject, disabled does not, explicitDataSet leaves it to a DataSet
	// a person writes.
	// +kubebuilder:validation:Enum="enabled";"disabled";"explicitDataSet"
	// +required
	Otherwise string `json:"otherwise,omitempty"`
}

// ---
// EnrollmentCondition is a part of the BackupEnrollmentPolicy schema.
type EnrollmentCondition struct {
	// The installations' cluster names (the enrollment's --cluster) where the condition holds.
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
	// The annotation's key.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	// +required
	Key string `json:"key,omitempty"`
	// The values the annotation may take; another value is a finding, not a decision.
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
	// The annotation's key. A value that names no BackupTier leaves the DataSet InvalidAnnotation.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	// +required
	Key string `json:"key,omitempty"`
}

// ---
// BackupEnrollmentPolicyProcedureRef is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyProcedureRef struct {
	// BackupProcedure or ClusterBackupProcedure.
	// +kubebuilder:validation:Enum="BackupProcedure";"ClusterBackupProcedure"
	// +required
	Kind string `json:"kind,omitempty"`
	// The procedure's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
	// A BackupProcedure's namespace; a ClusterBackupProcedure takes none.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ---
// BackupEnrollmentPolicySubject is a part of the BackupEnrollmentPolicy schema.
// +kubebuilder:validation:XValidation:rule=`has(self.scope) && self.scope == 'Cluster' ? has(self.dataSetNamespace) && !has(self.namespace) : !has(self.dataSetNamespace)`,message=`A cluster-scoped subject needs a DataSet namespace. Namespaced subjects use their own.`
type BackupEnrollmentPolicySubject struct {
	// The subject kind's API group and version, such as apps/v1.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	APIVersion string `json:"apiVersion,omitempty"`
	// The binding the registration records in the DataSet's status.enrollment.bindingRef.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BindingRef string `json:"bindingRef,omitempty"`
	// For a cluster-scoped kind: the namespace its DataSets are registered in.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	DataSetNamespace string `json:"dataSetNamespace,omitempty"`
	// The subject kind; the policy selects its instances.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +required
	Kind string `json:"kind,omitempty"`
	// Kubernetes label selector applied to resource instances during discovery.
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	LabelSelector string `json:"labelSelector,omitempty"`
	// Selects only the instance of this name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Name string `json:"name,omitempty"`
	// Selects only instances in this namespace; a cluster-scoped kind takes none.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Whether the kind is Namespaced (the default) or Cluster-scoped; a Cluster kind needs dataSetNamespace.
	// +kubebuilder:validation:Enum="Namespaced";"Cluster"
	// +optional
	Scope string `json:"scope,omitempty"`
}

// ---
// BackupEnrollmentPolicyTierAssignment is a part of the BackupEnrollmentPolicy schema.
type BackupEnrollmentPolicyTierAssignment struct {
	// The tier by the installation's cluster name.
	// +kubebuilder:validation:MaxProperties=128
	// +optional
	ByCluster map[string]ObjectName `json:"byCluster,omitempty"`
	// The tier in every other cluster.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +required
	Otherwise string `json:"otherwise,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &BackupEnrollmentPolicy{}, &BackupEnrollmentPolicyList{})
}
