package v1alpha2

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ---
// RetentionStrategy is a part of the RetentionStrategy schema.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,path=retentionstrategies,singular=retentionstrategy
type RetentionStrategy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec RetentionStrategySpec `json:"spec"`
}

// RetentionStrategyList is a list of RetentionStrategy objects.
//
// +kubebuilder:object:root=true
type RetentionStrategyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	// Items are the listed objects.
	Items []RetentionStrategy `json:"items"`
}

// ---
// RetentionStrategySpec is a part of the RetentionStrategy schema.
// +kubebuilder:validation:XValidation:rule=`self.windows.all(w, !has(w.select.firstSealedIn) || has(self.timezone))`,message=`Calendar selections require an explicit timezone.`
type RetentionStrategySpec struct {
	// +kubebuilder:validation:Enum="calendar/v1"
	// +required
	Engine string `json:"engine,omitempty"`
	// +kubebuilder:validation:Enum="UTC"
	// +optional
	Timezone string `json:"timezone,omitempty"`
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +required
	Windows []RetentionStrategyWindow `json:"windows,omitempty"`
}

// ---
// RetentionStrategyWindow is a part of the RetentionStrategy schema.
type RetentionStrategyWindow struct {
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=set
	// +required
	Copies []RetentionStrategyWindowCopy `json:"copies,omitempty"`
	// Requested recovery window. Independent data-class disposal ceilings still apply.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,5}(h|d|y)$`
	// +required
	KeepFor string `json:"keepFor,omitempty"`
	// +required
	Select RetentionStrategyWindowSelect `json:"select"`
}

// ---
// RetentionStrategyWindowCopy is a part of the RetentionStrategy schema.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=63
type RetentionStrategyWindowCopy string

// ---
// RetentionStrategyWindowSelect is a part of the RetentionStrategy schema.
// +kubebuilder:validation:XValidation:rule=`has(self.everySealedPoint) != has(self.firstSealedIn)`,message=`Select all sealed points or the first sealed point of each period.`
type RetentionStrategyWindowSelect struct {
	// +kubebuilder:validation:Enum=true
	// +optional
	EverySealedPoint bool `json:"everySealedPoint,omitempty"`
	// +kubebuilder:validation:Enum="calendarDay";"calendarWeek";"calendarMonth";"calendarYear"
	// +optional
	FirstSealedIn string `json:"firstSealedIn,omitempty"`
}

func init() {
	knownTypes = append(knownTypes, &RetentionStrategy{}, &RetentionStrategyList{})
}
