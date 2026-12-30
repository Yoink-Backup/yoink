package v1alpha2

// ---
// ReplacementStatus is what the coordinator records of a procedure's or runtime's replacements (spec.replaces): the
// restore tests that prove its declaration restores the points of what it replaces.
type ReplacementStatus struct {
	// ReplacementsVerified: True once a restore test of the oldest stored and the newest retained point of each replaced
	// generation or image of each data set passed, False naming the failed ones, Unknown while they run or while the
	// stored points cannot be read.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []Condition `json:"conditions,omitempty"`
	// The replacement declaration the checks are of: the object's generation.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// One restore test per replaced generation or image, data set and point.
	// +kubebuilder:validation:MaxItems=256
	// +listType=atomic
	// +optional
	ReplacementChecks []ReplacementCheck `json:"replacementChecks,omitempty"`
}

// ReplacementCheck is one restore test of a point that a replacement takes over.
type ReplacementCheck struct {
	// What is replaced: "generation <n>" of a procedure (of its UID), or a runtime's image digest.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Replaced string `json:"replaced"`
	// The data set, <namespace>/<name>.
	// +kubebuilder:validation:MaxLength=317
	// +required
	DataSet string `json:"dataSet"`
	// The point, by its ID.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	// +required
	Point string `json:"point"`
	// oldest of the replaced generation's or image's stored points, or newest of its retained ones.
	// +kubebuilder:validation:Enum="oldest";"newest"
	// +required
	Which string `json:"which"`
	// The Restore that tests it, in the data set's namespace.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Restore string `json:"restore,omitempty"`
	// How the restore test went; Skipped when the point could not be tested.
	// +kubebuilder:validation:Enum="Pending";"Running";"Succeeded";"Failed";"Skipped"
	// +required
	Result string `json:"result"`
	// Why it failed or was skipped.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Message string `json:"message,omitempty"`
}
