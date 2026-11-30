package api

// ReplacementStatusView is a procedure's or runtime's status as the coordinator records its replacement checks
// (v1alpha2's ReplacementStatus).
type ReplacementStatusView struct {
	Conditions         []ConditionView        `json:"conditions,omitempty"`
	ObservedGeneration int64                  `json:"observedGeneration,omitempty"`
	ReplacementChecks  []ReplacementCheckView `json:"replacementChecks,omitempty"`
}

// ReplacementCheckView is one restore test of a point a replacement takes over (v1alpha2's ReplacementCheck).
type ReplacementCheckView struct {
	Replaced string `json:"replaced"`
	DataSet  string `json:"dataSet"`
	Point    string `json:"point"`
	Which    string `json:"which"`
	Restore  string `json:"restore,omitempty"`
	Result   string `json:"result"`
	Message  string `json:"message,omitempty"`
}

// ConditionView is a status condition as the platform's resources record it (v1alpha2's Condition).
type ConditionView struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observedGeneration,omitempty"`
	LastTransitionTime string `json:"lastTransitionTime"`
}
