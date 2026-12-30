// Package failure is the platform's catalog of failure classes: why a backup, restore or restore-test step failed, in
// plain words and with what to do next. The coordinator records a failed step's class; the web console, the command line
// and the MCP server explain it from this one catalog, so all three say the same. A procedure may declare which of its
// tool's messages mean one of the declarable classes; every other class the platform finds itself.
package failure

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
)

// Class names one kind of failure, as a Kubernetes reason does: CamelCase, stable, recorded in a step's status.
type Class string

// The classes the platform finds itself, from what Kubernetes and its own checks observed.
const (
	// Timeout: the step ran past its deadline.
	Timeout Class = "Timeout"
	// OutOfMemory: the step's container was killed for exceeding its memory limit.
	OutOfMemory Class = "OutOfMemory"
	// Evicted: Kubernetes evicted the step's Pod.
	Evicted Class = "Evicted"
	// ImageUnavailable: a container image of the step could not be pulled.
	ImageUnavailable Class = "ImageUnavailable"
	// QuotaExceeded: the namespace's ResourceQuota refused an object of the step.
	QuotaExceeded Class = "QuotaExceeded"
	// StorageQuotaExceeded: a storage quota whose enforcement is Refuse is exceeded, so the capture did not start.
	StorageQuotaExceeded Class = "StorageQuotaExceeded"
	// NamespaceHeld: the data set's namespace is held (label yoink-backup.org/hold), so no scheduled run started.
	NamespaceHeld Class = "NamespaceHeld"
	// VerifyMismatch: data did not match the length or checksum its record holds.
	VerifyMismatch Class = "VerifyMismatch"
	// InvalidDeclaration: a declaration the step needs (procedure, grant, binding format, target profile) is missing
	// or does not fit.
	InvalidDeclaration Class = "InvalidDeclaration"
	// InputMissing: a Secret, ConfigMap or key that the step's grant names did not exist within the step deadline, as
	// while its store is not ready yet and its provisioner has not written it.
	InputMissing Class = "InputMissing"
	// ToolFailed: the step's program exited with an error none of the procedure's declared messages matched.
	ToolFailed Class = "ToolFailed"
	// CaptureInputUpdated: a pinned input changed before the capture Job could start.
	CaptureInputUpdated Class = "CaptureInputUpdated"
	// PlatformError: the platform's own program failed.
	PlatformError Class = "PlatformError"
	// TargetNotIsolated: a restore test's target reached the network or held an API token, or did not prove it could
	// not, so no restore step ran into it.
	TargetNotIsolated Class = "TargetNotIsolated"
	// Stopped: a person stopped the run (its spec.stop); no failure of the data or the platform.
	Stopped Class = "Stopped"
	// SubjectNotReady: the first scheduled backup of a data set whose subject had never been Ready waited for it, and its
	// slot passed before the subject reported Ready, so nothing ran.
	SubjectNotReady Class = "SubjectNotReady"
	// AdmissionRefused: the cluster's admission (the restore reviewer, a policy) refused to create a scheduled run.
	AdmissionRefused Class = "AdmissionRefused"
	// Unschedulable: a Pod of the run found no node with room for it within the placement deadline.
	Unschedulable Class = "Unschedulable"
	// CopyUnavailable: the site a restore test names does not hold the point, or its copy there could not be read.
	CopyUnavailable Class = "CopyUnavailable"
)

// The classes a procedure may declare for its tool's messages.
const (
	// AuthenticationFailed: the tool could not sign in to the data store.
	AuthenticationFailed Class = "AuthenticationFailed"
	// PermissionDenied: the tool signed in but lacked a right.
	PermissionDenied Class = "PermissionDenied"
	// SourceUnreachable: the tool could not reach the data store.
	SourceUnreachable Class = "SourceUnreachable"
	// SourceBusy: a resource of the data store is in a transient state, being created, changed or deleted; trying
	// again later succeeds.
	SourceBusy Class = "SourceBusy"
	// VersionMismatch: the tool's version does not fit the data store's.
	VersionMismatch Class = "VersionMismatch"
	// StorageFull: a volume the tool writes to ran full.
	StorageFull Class = "StorageFull"
	// DataInvalid: the tool found the data it reads damaged or not in the expected format.
	DataInvalid Class = "DataInvalid"
)

// Explanation is a class in plain words: what happened, and what to do about it.
type Explanation struct {
	Summary string `json:"summary"`
	Action  string `json:"action"`
}

type entry struct {
	Explanation
	declarable bool
	// transient: the class says nothing of the data or the procedure, so the same run may pass when tried again
	transient bool
}

var catalog = map[Class]entry{
	Timeout: {Explanation: Explanation{
		Summary: "The step ran longer than its deadline and was stopped.",
		Action:  "Check whether the data store was slow or the data grew; if the step needs longer, raise the coordinator's step deadline.",
	}},
	OutOfMemory: {Explanation: Explanation{
		Summary: "The step ran out of memory and was killed.",
		Action:  "Raise the memory limit of the step in its procedure (resources.limits.memory).",
	}},
	Evicted: {transient: true, Explanation: Explanation{
		Summary: "Kubernetes evicted the step from its node.",
		Action:  "The node ran short of resources; the next run tries again. If it repeats, look at the node.",
	}},
	ImageUnavailable: {transient: true, Explanation: Explanation{
		Summary: "A container image of the step could not be pulled.",
		Action:  "Check that the runtime's image exists in the registry and that the cluster can pull it.",
	}},
	QuotaExceeded: {Explanation: Explanation{
		Summary: "The namespace's resource quota had no room for the step.",
		Action:  "Free room in the namespace's ResourceQuota or raise it, then start the run again.",
	}},
	StorageQuotaExceeded: {Explanation: Explanation{
		Summary: "A storage quota that refuses new captures is exceeded, so the backup did not start. Nothing was deleted, and the existing recovery points stay restorable.",
		Action:  "Read which quota in the message. Ask the platform's operators to raise it, lower what the data set keeps, or wait until stored points expire; backups start again once the quota's scope is below its limit.",
	}},
	NamespaceHeld: {Explanation: Explanation{
		Summary: "The data set's namespace is held, as while a restore's writers wait for their stores, so the scheduled backup or restore test did not start. Nothing was deleted.",
		Action:  "Read why in the message. Scheduled runs start again with the next slot once the namespace's hold label is gone.",
	}},
	VerifyMismatch: {Explanation: Explanation{
		Summary: "The data did not match the size or checksum its backup recorded.",
		Action:  "The recovery point or its copy may be damaged: test another point and tell the platform's operators.",
	}},
	InvalidDeclaration: {Explanation: Explanation{
		Summary: "A declaration the step needs is missing or does not fit.",
		Action:  "Check the data set's procedure, grant, binding format and target profile named in the message.",
	}},
	InputMissing: {Explanation: Explanation{
		Summary: "A Secret, ConfigMap or key the step's grant names did not exist, and did not appear within the step deadline.",
		Action:  "Check that the data store is ready and that whatever writes the named Secret or ConfigMap, usually the store's provisioner, has written it with the granted keys.",
	}},
	ToolFailed: {Explanation: Explanation{
		Summary: "The step's program failed.",
		Action:  "Read what the program logged for this attempt.",
	}},
	CaptureInputUpdated: {Explanation: Explanation{
		Summary: "A capture input changed after approval and before the step started.",
		Action:  "Check what updated the input. The scheduler can start one fresh capture in the same slot. For a requested backup, request another when the input is stable.",
	}},
	PlatformError: {Explanation: Explanation{
		Summary: "The backup platform's own program failed at this step.",
		Action:  "Read the message and tell the platform's operators.",
	}},
	TargetNotIsolated: {Explanation: Explanation{
		Summary: "The restore test's target could reach other systems or held an API token, or could not show it could not, so nothing was restored into it.",
		Action:  "Read which check reached what in the restore's isolation status, and have the platform's operators fix the network policy for yoink-target Pods before testing again.",
	}},
	Stopped: {Explanation: Explanation{
		Summary: "A person stopped the run before it finished.",
		Action:  "Start it again when it should run; a schedule's next slot runs as usual.",
	}},
	SubjectNotReady: {Explanation: Explanation{
		Summary: "The data set's first backup waited for its store to report Ready, and its slot passed before it did, so nothing ran. Nothing failed and nothing was deleted.",
		Action:  "Read in the message which condition of the store is not Ready and why; the next slot waits for it again. Once the store has been Ready, a backup no longer waits for it.",
	}},
	AdmissionRefused: {Explanation: Explanation{
		Summary: "The cluster refused to create the scheduled restore test, so it did not run; the data set's backups go on.",
		Action:  "Read the refusal's message: the restore reviewer's names what it could not check, which is usually a right its role lacks or a registration that changed. Tell the platform's operators.",
	}},
	Unschedulable: {transient: true, Explanation: Explanation{
		Summary: "A Pod of the run found no node with room for it within the placement deadline, so the run ended without a result. Nothing was deleted.",
		Action:  "Read in the message which Pod waited where and the scheduler's reasons. Give the cluster room for the run's Pods, such as a larger node pool limit or fewer requests on the nodes; the next run tries again.",
	}},
	CopyUnavailable: {Explanation: Explanation{
		Summary: "The copy of the recovery point at the site the restore test names was missing or could not be read, so nothing was restored. No other copy was tested in its place.",
		Action:  "Read in the message which site and why. For a missing copy look at the copier's last runs and the point's age at that site; for a missing key have the platform's operators give the broker the site's read-only key.",
	}},
	AuthenticationFailed: {declarable: true, Explanation: Explanation{
		Summary: "The step could not sign in to the data store.",
		Action:  "Check the credential the step's grant provides and whether the data store accepts it.",
	}},
	PermissionDenied: {declarable: true, Explanation: Explanation{
		Summary: "The step signed in to the data store but lacks a right it needs.",
		Action:  "Give the backup's sign-in the rights its procedure documents.",
	}},
	SourceUnreachable: {declarable: true, transient: true, Explanation: Explanation{
		Summary: "The step could not reach the data store.",
		Action:  "Check that the data store runs and that its network policy lets the step connect.",
	}},
	SourceBusy: {declarable: true, transient: true, Explanation: Explanation{
		Summary: "A resource of the data store was being created, changed or deleted, so the step could not use it then.",
		Action:  "Nothing needs to change when a later try passes: a list step runs the failed item again after growing pauses, and a change test tries once more. If it repeats, look at what else creates, changes or deletes the data store's resources at that time.",
	}},
	VersionMismatch: {declarable: true, Explanation: Explanation{
		Summary: "The step's program does not fit the data store's version.",
		Action:  "Use a runtime whose program matches the data store's version.",
	}},
	StorageFull: {declarable: true, Explanation: Explanation{
		Summary: "A volume the step writes to ran full.",
		Action:  "Raise the size of the run volume or of the target's storage.",
	}},
	DataInvalid: {declarable: true, Explanation: Explanation{
		Summary: "The step found the data it reads damaged or in an unexpected format.",
		Action:  "Test another recovery point and tell the platform's operators.",
	}},
}

// Classes lists every class of the catalog, sorted.
func Classes() []Class {
	out := make([]Class, 0, len(catalog))
	for c := range catalog {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// Known reports whether name is a class of the catalog.
func Known(name string) bool {
	_, ok := catalog[Class(name)]
	return ok
}

// Transient reports whether a class is one of the transient ones, Evicted, ImageUnavailable, SourceUnreachable,
// SourceBusy and Unschedulable: a failure that says nothing of the data or the procedure, which a change test tries once more.
func Transient(c Class) bool { return catalog[c].transient }

// Declarable reports whether a procedure may declare name for its tool's messages.
func Declarable(name string) bool { return catalog[Class(name)].declarable }

// Explain is the plain wording of a class; false for a class the catalog does not know.
func Explain(c Class) (Explanation, bool) {
	e, ok := catalog[c]
	return e.Explanation, ok
}

// classedError is an error with the class of the failure it reports.
type classedError struct {
	class Class
	err   error
}

func (e classedError) Error() string { return e.err.Error() }
func (e classedError) Unwrap() error { return e.err }

// Classed gives err the class c; nil stays nil.
func Classed(c Class, err error) error {
	if err == nil {
		return nil
	}
	return classedError{class: c, err: err}
}

// ClassOf is the class of the outermost classed error in err's chain; empty when nobody classed it.
func ClassOf(err error) Class {
	var c classedError
	if errors.As(err, &c) {
		return c.class
	}
	return ""
}

// Declared is a class of the catalog that a procedure action declares for its tool's standard error: a line
// the RE2 pattern matches means that class.
type Declared struct {
	Class   string `json:"class"`
	Pattern string `json:"pattern"`
}

// The most failures an action declares, and the longest pattern.
const (
	maxFailures       = 32
	maxFailurePattern = 512
)

// CheckDeclared validates an action's declared failures: each names a class the catalog lets a procedure declare and
// a pattern that compiles and matches not every line.
func CheckDeclared(failures []Declared) error {
	if len(failures) > maxFailures {
		return fmt.Errorf("an action declares at most %d failures", maxFailures)
	}
	for _, f := range failures {
		if !Declarable(f.Class) {
			return fmt.Errorf("failure class %q is none a procedure may declare", f.Class)
		}
		if f.Pattern == "" || len(f.Pattern) > maxFailurePattern {
			return fmt.Errorf("the pattern of failure class %s must have 1 to %d characters", f.Class, maxFailurePattern)
		}
		re, err := regexp.Compile(f.Pattern)
		if err != nil {
			return fmt.Errorf("the pattern of failure class %s: %w", f.Class, err)
		}
		if re.MatchString("") {
			return fmt.Errorf("the pattern of failure class %s matches an empty line", f.Class)
		}
	}
	return nil
}
