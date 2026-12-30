package api

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Procedure-bound resources: registrations, capture runs, and the admin's tiers and placement (package placement).
var (
	Backups             = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backups"}
	BackupTiers         = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backuptiers"}
	BackupPlans         = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backupplans"}
	BackupSites         = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backupsites"}
	BackupStores        = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backupstores"}
	RetentionStrategies = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "retentionstrategies"}
	BackupQuotas        = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "backupquotas"}
	Preservations       = schema.GroupVersionResource{Group: Group, Version: Version, Resource: "preservations"}
)

// Backup run phases. A run captures, then seals its point; Succeeded means the point is in the repository.
const (
	RunRunning   = "Running"
	RunCaptured  = "Captured"
	RunSucceeded = "Succeeded"
	RunFailed    = "Failed"
	// RunStopped: a person's stop (RunStop) ended the run; also a stopped procedure Restore's phase and step state.
	RunStopped = "Stopped"
	// RunSubjectNotReady: the first slot of a data set whose subject has never been Ready passed while the Backup
	// waited for it; nothing ran and nothing failed, and the next slot tries again.
	RunSubjectNotReady = "SubjectNotReady"
)

// RestoreFinished reports whether a procedure Restore's phase is final: it succeeded, failed or a person stopped it;
// the coordinator runs no step of it again and the broker hands out its point no more.
func RestoreFinished(phase string) bool {
	return phase == Succeeded || phase == Failed || phase == RunStopped
}

// RunStop is a person's request to stop a running Backup or procedure Restore, its spec.stop: who asked, as admission
// stamped them, and why.
type RunStop struct {
	RequestedBy string `json:"requestedBy"`
	Reason      string `json:"reason,omitempty"`
}

// Said is the stop as the run's outcome says it: Stopped by <person>[: <reason>].
func (s RunStop) Said() string {
	if s.Reason == "" {
		return "Stopped by " + s.RequestedBy
	}
	return "Stopped by " + s.RequestedBy + ": " + s.Reason
}

// MaxCadence is the longest cadence a tier may name: a year (366 days).
const MaxCadence = 366 * 24 * time.Hour

// ParseCadence reads a tier cadence such as 30m, 6h or 1d, up to MaxCadence.
func ParseCadence(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("invalid cadence %q", s)
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid cadence %q", s)
	}
	unit := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour}[s[len(s)-1]]
	if unit == 0 || n > int(MaxCadence/unit) {
		return 0, fmt.Errorf("invalid cadence %q: at most %s", s, MaxCadence)
	}
	return time.Duration(n) * unit, nil
}

// ScheduleStatus is the part of a procedure-bound DataSet's status that the coordinator's scheduler writes: when its
// next backup and restore test are due and by which tier rule, and the backup slots an unfinished earlier run held up.
type ScheduleStatus struct {
	// OnDemand says that the scheduler starts no backup and no restore test of the data set: a person or a change test
	// does. Then nothing is due.
	OnDemand        bool     `json:"onDemand,omitempty"`
	NextBackup      *NextRun `json:"nextBackup,omitempty"`
	NextRestoreTest *NextRun `json:"nextRestoreTest,omitempty"`
	// WaitingSlot is the current slot while its Backup waits for an unfinished earlier run; SkippedSlot the newest slot
	// that passed without its Backup for that reason.
	WaitingSlot *BlockedSlot `json:"waitingSlot,omitempty"`
	SkippedSlot *BlockedSlot `json:"skippedSlot,omitempty"`
	// RefusedRestoreTest is the newest scheduled restore test the cluster's admission refused to create, until one is
	// admitted again.
	RefusedRestoreTest *RefusedRun `json:"refusedRestoreTest,omitempty"`
	// RestoreTestCadences is how often each selection is tested at each site the rules name, where the tier's rules
	// select more than the newest point or name a site; unset otherwise.
	RestoreTestCadences []TestCadence `json:"restoreTestCadences,omitempty"`
	// UnavailableRestoreTests are the selections of the tier's rules that cannot be tested now.
	UnavailableRestoreTests []UnavailableTest `json:"unavailableRestoreTests,omitempty"`
	// RefusedBackup is the newest scheduled backup the platform refused to start, under an exceeded quota that
	// refuses captures, until one starts again.
	RefusedBackup *RefusedRun `json:"refusedBackup,omitempty"`
}

// RefusedRun is a scheduled run the cluster refused to create: its slot, its tier rule (from 1), why in the platform's
// failure class and the refusal's own message, such as the restore reviewer's.
type RefusedRun struct {
	Slot    metav1.Time   `json:"slot"`
	Rule    int           `json:"rule,omitempty"`
	Class   failure.Class `json:"class"`
	Message string        `json:"message"`
}

// The points a restore-test rule selects (BackupTier spec.restoreTests[].select).
const (
	SelectLatest = "latest"
	SelectOldest = "oldest"
	SelectRandom = "random"
)

// Why a restore test a tier's rule asks for cannot be started (UnavailableTest.Reason).
const (
	// ReasonNoEligiblePoint: no point of the selection stays kept long enough for a test.
	ReasonNoEligiblePoint = "NoEligiblePoint"
	// ReasonPickFailed: the newest attempt to pick the point failed, such as for a point that cannot be read.
	ReasonPickFailed = "PickFailed"
	// ReasonUnsupportedSelection: this build does not know the selection, such as one a newer CRD accepts.
	ReasonUnsupportedSelection = "UnsupportedSelection"
)

// UnavailableTest is a selection of a tier's restore-test rule that cannot be tested now, and why.
type UnavailableTest struct {
	Select string `json:"select"`
	// Site is the site whose copy the rule tests, where it names one.
	Site    string `json:"site,omitempty"`
	Rule    int    `json:"rule"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// CoveredTest is another selection, and its slot, that a restore test stands for because it came to the same point.
type CoveredTest struct {
	Select string      `json:"select"`
	Slot   metav1.Time `json:"slot"`
}

// TestCadence is how often the tier's rules test one selection of a data set's points at one site: the shortest cadence
// of the rules that select it there. Site is empty for the rules that name none.
type TestCadence struct {
	Tier   string `json:"tier"`
	Select string `json:"select"`
	Site   string `json:"site,omitempty"`
	Every  string `json:"every"`
}

// NextRun is when a scheduled run is due and the tier rule that decides it: the tier, its cadence as the tier names it
// and, for a restore test, the rule's number in the tier's restoreTests (from 1), the points it selects and the site
// whose copy it reads, where the rule names one.
type NextRun struct {
	At     metav1.Time `json:"at"`
	Tier   string      `json:"tier"`
	Every  string      `json:"every"`
	Rule   int         `json:"rule,omitempty"`
	Select string      `json:"select,omitempty"`
	Site   string      `json:"site,omitempty"`
}

// BlockedSlot is a backup slot and the run that held it up.
type BlockedSlot struct {
	Slot      metav1.Time `json:"slot"`
	BlockedBy string      `json:"blockedBy"`
}

// RunSchedule is what started a scheduled run, as the scheduler records it in the run's spec: the tier's slot, the tier and
// its cadence as the tier names it and, for a restore test, the rule's number in the tier's restoreTests (from 1) and the
// points it selects. Admission accepts it from the scheduler only.
type RunSchedule struct {
	Slot   metav1.Time `json:"slot"`
	Tier   string      `json:"tier"`
	Every  string      `json:"every"`
	Rule   int         `json:"rule,omitempty"`
	Select string      `json:"select,omitempty"`
	// Site is the BackupSite whose copy a restore test reads, and no other, where its rule names one.
	Site string `json:"site,omitempty"`
	// Covers are the other selections a restore test stands for, having come to the same point.
	Covers []CoveredTest `json:"covers,omitempty"`
}

// RunName combines a dataset stem with a short DNS label identifying the run. At the Kubernetes name limit
// it keeps a readable prefix and a digest of the complete stem. A separate suffix label distinguishes compact names.
func RunName(stem, suffix string) string {
	if len(stem)+1+len(suffix) < validation.DNS1123SubdomainMaxLength {
		return stem + "-" + suffix
	}
	sum := sha256.Sum256([]byte(stem))
	return fmt.Sprintf("%s.%x.%s", strings.TrimRight(stem[:min(40, len(stem))], ".-"), sum[:16], suffix)
}

// RequestedRunName names a manual run by dataset, request marker and UTC time to the second.
func RequestedRunName(dataSet, marker string, now time.Time) string {
	return RunName(dataSet, marker+now.UTC().Format("20060102t150405z"))
}

// SealedPoint tracks the newest successful Backup that names a point for one DataSet.
type SealedPoint struct {
	// ID names the point, or is empty before the first sealed point.
	ID      string
	created time.Time
}

// WithBackup includes one Backup of the same DataSet. For equal creation times, the later list entry wins.
func (p SealedPoint) WithBackup(b *unstructured.Unstructured) SealedPoint {
	phase, _, _ := unstructured.NestedString(b.Object, "status", "phase")
	if phase != RunSucceeded {
		return p
	}
	id, _, _ := unstructured.NestedString(b.Object, "status", "point", "id")
	if id != "" {
		created := b.GetCreationTimestamp().Time
		if !created.Before(p.created) {
			return SealedPoint{ID: id, created: created}
		}
	}
	return p
}

// NewestPoint is the newest sealed point of a DataSet among Backups: the ID of the newest one that succeeded and names
// a point, by creation; empty when there is none.
func NewestPoint(runs []unstructured.Unstructured, namespace, dataSet string) string {
	var latest SealedPoint
	for i := range runs {
		b := &runs[i]
		name, _, _ := unstructured.NestedString(b.Object, "spec", "dataSetRef", "name")
		if b.GetNamespace() == namespace && name == dataSet {
			latest = latest.WithBackup(b)
		}
	}
	return latest.ID
}

// ChangeTest is a change test's record on its Backup or Restore (spec.changeTest): the procedure's content digest
// (contentdigest) it proves and the platform image its steps run with. Only the coordinator writes one.
type ChangeTest struct {
	Digest    string `json:"digest"`
	StepImage string `json:"stepImage"`
}
