package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// ClusterRecoveryTargetProfile is a part of the ClusterRecoveryTargetProfile schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=clusterrecoverytargetprofiles,singular=clusterrecoverytargetprofile
type ClusterRecoveryTargetProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec ClusterRecoveryTargetProfileSpec `json:"spec"`
}

// ClusterRecoveryTargetProfileList is a list of ClusterRecoveryTargetProfile objects.
//
// +kubebuilder:object:root=true
type ClusterRecoveryTargetProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []ClusterRecoveryTargetProfile `json:"items"`
}

// ---
// RecoveryTargetProfile is a part of the RecoveryTargetProfile schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,path=recoverytargetprofiles,singular=recoverytargetprofile
type RecoveryTargetProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec RecoveryTargetProfileSpec `json:"spec"`
}

// RecoveryTargetProfileList is a list of RecoveryTargetProfile objects.
//
// +kubebuilder:object:root=true
type RecoveryTargetProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []RecoveryTargetProfile `json:"items"`
}

// ---
// ClusterRecoveryTargetProfileSpec is a part of the ClusterRecoveryTargetProfile schema.
// +kubebuilder:validation:XValidation:rule=`self.services.all(k, !has(self.services[k].initializeFrom) || (has(self.requires) && self.services[k].initializeFrom in self.requires))`,message=`Each service initializer must name a required recovery point.`
// +kubebuilder:validation:XValidation:rule=`self.bindings.all(k, !has(self.bindings[k].from) || (self.bindings[k].from.split('.')[0] in self.services && (!self.bindings[k].from.contains('.') || !has(self.services[self.bindings[k].from.split('.')[0]].outputs) || self.bindings[k].from.split('.')[1] in self.services[self.bindings[k].from.split('.')[0]].outputs)))`,message=`A binding source must name a declared service or one of its declared outputs.`
type ClusterRecoveryTargetProfileSpec struct {
	// +kubebuilder:validation:MaxProperties=64
	// +required
	Bindings map[string]ProfileBinding `json:"bindings,omitempty"`
	// +kubebuilder:validation:Enum="private"
	// +required
	Isolation string `json:"isolation,omitempty"`
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Requires map[string]ProfileRequirement `json:"requires,omitempty"`
	// +kubebuilder:validation:MaxProperties=32
	// +required
	Services map[string]ProfileService `json:"services,omitempty"`
	// +required
	Storage ClusterRecoveryTargetProfileStorage `json:"storage"`
}

// ---
// ProfileBinding is a part of the ClusterRecoveryTargetProfile schema.
// +kubebuilder:validation:XValidation:rule=`has(self.from) || has(self.configRef)`,message=`A binding requires a service source or a retained configuration asset.`
type ProfileBinding struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z][A-Za-z0-9_-]*)?$`
	// +kubebuilder:validation:MaxLength=201
	// +optional
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Grant []ProfileBindingGrantItem `json:"grant,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Inputs []ProfileBindingInput `json:"inputs,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	Volumes []ProfileBindingVolume `json:"volumes,omitempty"`
}

// ---
// ProfileBindingGrantItem is a part of the ClusterRecoveryTargetProfile schema.
// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
// +kubebuilder:validation:MaxLength=100
type ProfileBindingGrantItem string

// ---
// ProfileBindingInput is a part of the ClusterRecoveryTargetProfile schema.
// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*(\.[A-Za-z][A-Za-z0-9_-]*){0,2}$`
// +kubebuilder:validation:MaxLength=253
type ProfileBindingInput string

// ---
// ProfileBindingVolume is a part of the ClusterRecoveryTargetProfile schema.
type ProfileBindingVolume struct {
	// +kubebuilder:validation:Enum="readOnly";"readWrite"
	// +required
	Access string `json:"access,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// ProfileRequirement is a part of the ClusterRecoveryTargetProfile schema.
type ProfileRequirement struct {
	// +required
	DataSetRef ProfileRequirementDataSetRef `json:"dataSetRef"`
	// +kubebuilder:validation:Enum="recoveryPointSet"
	// +required
	From string `json:"from,omitempty"`
	// +kubebuilder:validation:Enum="recordedCompatiblePoint"
	// +required
	Match string `json:"match,omitempty"`
}

// ---
// ProfileRequirementDataSetRef is a part of the ClusterRecoveryTargetProfile schema.
type ProfileRequirementDataSetRef struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	Name string `json:"name,omitempty"`
}

// ---
// ProfileService is a part of the ClusterRecoveryTargetProfile schema.
type ProfileService struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	ImageRef string `json:"imageRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	InitializeFrom string `json:"initializeFrom,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Inputs []ProfileBindingInput `json:"inputs,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Outputs []ProfileBindingGrantItem `json:"outputs,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	Volumes []ProfileBindingVolume `json:"volumes,omitempty"`
}

// ---
// ClusterRecoveryTargetProfileStorage is a part of the ClusterRecoveryTargetProfile schema.
type ClusterRecoveryTargetProfileStorage struct {
	// +kubebuilder:validation:Enum="required"
	// +required
	Encryption string `json:"encryption,omitempty"`
	// +kubebuilder:validation:Enum="request"
	// +required
	Lifetime string `json:"lifetime,omitempty"`
}

// ---
// RecoveryTargetProfileSpec is a part of the RecoveryTargetProfile schema.
// +kubebuilder:validation:XValidation:rule=`self.services.all(k, !has(self.services[k].initializeFrom) || (has(self.requires) && self.services[k].initializeFrom in self.requires))`,message=`Each service initializer must name a required recovery point.`
// +kubebuilder:validation:XValidation:rule=`self.bindings.all(k, !has(self.bindings[k].from) || (self.bindings[k].from.split('.')[0] in self.services && (!self.bindings[k].from.contains('.') || !has(self.services[self.bindings[k].from.split('.')[0]].outputs) || self.bindings[k].from.split('.')[1] in self.services[self.bindings[k].from.split('.')[0]].outputs)))`,message=`A binding source must name a declared service or one of its declared outputs.`
type RecoveryTargetProfileSpec struct {
	// +kubebuilder:validation:MaxProperties=64
	// +required
	Bindings map[string]ProfileBinding `json:"bindings,omitempty"`
	// +kubebuilder:validation:Enum="private"
	// +required
	Isolation string `json:"isolation,omitempty"`
	// +kubebuilder:validation:MaxProperties=16
	// +optional
	Requires map[string]ProfileRequirement `json:"requires,omitempty"`
	// +kubebuilder:validation:MaxProperties=32
	// +required
	Services map[string]RecoveryTargetProfileServicesValue `json:"services,omitempty"`
	// +required
	Storage ClusterRecoveryTargetProfileStorage `json:"storage"`
}

// ---
// RecoveryTargetProfileServicesValue is a part of the RecoveryTargetProfile schema.
type RecoveryTargetProfileServicesValue struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ConfigRef string `json:"configRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +required
	ImageRef string `json:"imageRef,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	InitializeFrom string `json:"initializeFrom,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Inputs []ProfileBindingInput `json:"inputs,omitempty"`
	// +kubebuilder:validation:Enum="ClusterRecoveryService";"RecoveryService"
	// +kubebuilder:default=ClusterRecoveryService
	// +optional
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:validation:MaxItems=32
	// +listType=set
	// +optional
	Outputs []ProfileBindingGrantItem `json:"outputs,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	// +optional
	Volumes []ProfileBindingVolume `json:"volumes,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &ClusterRecoveryTargetProfile{}, &ClusterRecoveryTargetProfileList{}, &RecoveryTargetProfile{}, &RecoveryTargetProfileList{})
}
