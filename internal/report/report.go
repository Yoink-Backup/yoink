// Package report is yoink report's audit report: per registered data set, whether each control of its protection holds,
// with the evidence. It reads with the caller's own identity and writes nothing. A control is compliant only on facts
// that were read and are current; what is missing, stale or unreadable is insufficient data.
package report

import (
	"time"
)

// SchemaVersion names the JSON form. A change that removes or renames a field, or changes a meaning, changes it.
const SchemaVersion = "yoink.report/v1"

// Status is how a control, or a data set, ended.
type Status string

// A data set's status is the worst of its controls': non-compliant, else insufficient data, else compliant.
const (
	Compliant    Status = "compliant"
	NonCompliant Status = "nonCompliant"
	Insufficient Status = "insufficientData"
)

// The controls of every data set, in the report's order.
const (
	ControlRegistered  = "registeredUnderTier"
	ControlFreshness   = "newestPointAge"
	ControlRetention   = "retentionAndLocks"
	ControlCopies      = "independentCopies"
	ControlRestoreTest = "restoreTest"
)

// Exit codes of a report that was made. ExitInsufficient also stands for a report that assessed no data set.
const (
	ExitCompliant    = 0
	ExitNonCompliant = 3
	ExitInsufficient = 4
)

// Report is the audit report.
type Report struct {
	SchemaVersion string    `json:"schemaVersion"`
	GeneratedAt   time.Time `json:"generatedAt"`
	Cluster       string    `json:"cluster"`
	Program       string    `json:"programVersion"`
	Scope         Scope     `json:"scope"`
	Summary       Summary   `json:"summary"`
	DataSets      []DataSet `json:"dataSets"`
	// NotAssessed are the registered data sets no control applies to, with why.
	NotAssessed []Skipped `json:"notAssessed"`
	// Sources are the reads the report rests on, and why one failed.
	Sources []Source `json:"sources"`
}

// Scope is what the report covers: the registered data sets of one namespace, or of every namespace when empty.
type Scope struct {
	Namespace string `json:"namespace"`
	Inventory string `json:"inventory"`
}

// Summary counts the data sets by their status.
type Summary struct {
	Compliant        int `json:"compliant"`
	NonCompliant     int `json:"nonCompliant"`
	InsufficientData int `json:"insufficientData"`
	NotAssessed      int `json:"notAssessed"`
}

// DataSet is one data set's controls.
type DataSet struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	Tier      string    `json:"tier,omitempty"`
	Status    Status    `json:"status"`
	Controls  []Control `json:"controls"`
}

// Skipped is a data set the report does not assess.
type Skipped struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Reason    string `json:"reason"`
}

// Source is one read and, when it failed, why.
type Source struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

// Control is one control of a data set: its status, why, and the facts.
type Control struct {
	ID       string   `json:"id"`
	Status   Status   `json:"status"`
	Reason   string   `json:"reason"`
	Evidence Evidence `json:"evidence"`
}

// Evidence is the facts a control was judged on; each control sets the fields that concern it.
type Evidence struct {
	Tier            string      `json:"tier,omitempty"`
	EnrollmentState string      `json:"enrollmentState,omitempty"`
	Point           *Point      `json:"point,omitempty"`
	LimitSeconds    int64       `json:"limitSeconds,omitempty"`
	PointsChecked   int         `json:"pointsChecked,omitempty"`
	Locks           []SiteLocks `json:"locks,omitempty"`
	Findings        []string    `json:"findings,omitempty"` // the violations and gaps, the first maxFindings
	Domains         []string    `json:"failureDomains,omitempty"`
	RequiredDomains int         `json:"requiredFailureDomains,omitempty"`
	// CopyBudgetSeconds is how long one copier write after capture was allowed to take, and CopyBudgetSource who says:
	// "option", "ageReader" or "default".
	CopyBudgetSeconds int64                `json:"copyBudgetSeconds,omitempty"`
	CopyBudgetSource  string               `json:"copyBudgetSource,omitempty"`
	RestoreTest       *RestoreTestEvidence `json:"restoreTest,omitempty"`
	// Selections is each point selection's restore test, where the tier tests more than the newest point; RestoreTest
	// and LimitSeconds are then those of the selection that decides the control.
	Selections []SelectionEvidence `json:"restoreTestSelections,omitempty"`
}

// SelectionEvidence is how the restore test of one point selection ended, at the site whose copy the tier's rule names,
// if any.
type SelectionEvidence struct {
	Select       string               `json:"select"`
	Site         string               `json:"site,omitempty"`
	Status       Status               `json:"status"`
	Reason       string               `json:"reason"`
	LimitSeconds int64                `json:"limitSeconds,omitempty"`
	RestoreTest  *RestoreTestEvidence `json:"restoreTest,omitempty"`
}

// Point is a recovery point: its ID, when it was taken and how old that was at the report.
type Point struct {
	ID         string    `json:"id,omitempty"`
	Run        string    `json:"run"`
	Taken      time.Time `json:"taken"`
	AgeSeconds int64     `json:"ageSeconds"`
}

// SiteLocks is what the age reader found of the data set's object locks at one site.
type SiteLocks struct {
	Site   string           `json:"site"`
	Polled time.Time        `json:"polled"`
	Wrong  map[string]int64 `json:"wrong"`
	Unread int64            `json:"unread"`
}

// RestoreTestEvidence is the last restore test.
type RestoreTestEvidence struct {
	Restore        string     `json:"restore"`
	Record         string     `json:"record"` // where the platform keeps its full record
	Finished       *time.Time `json:"finished,omitempty"`
	Phase          string     `json:"phase"`
	Class          string     `json:"class,omitempty"`
	Point          string     `json:"point,omitempty"`
	Seconds        *int64     `json:"durationSeconds,omitempty"`
	DataAgeSeconds *int64     `json:"restoredDataAgeSeconds,omitempty"`
	RequestedBy    string     `json:"requestedBy,omitempty"`
	TargetRemoved  string     `json:"targetRemoved"`
}

// ExitCode is the report's verdict for automation.
func (r Report) ExitCode() int {
	switch {
	case r.Summary.NonCompliant > 0:
		return ExitNonCompliant
	case r.Summary.InsufficientData > 0 || r.Summary.Compliant == 0:
		return ExitInsufficient
	}
	return ExitCompliant
}
