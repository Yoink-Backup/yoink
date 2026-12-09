package statusview

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// The kinds of a run as people name them: a backup, a restore test (a restore into a throwaway target, checked and
// deleted) or a restore (beside the live data, or switching the app to it).
const (
	RunBackup  = "backup"
	RunTest    = "test"
	RunRestore = "restore"
)

// The outcomes of a run.
const (
	OutcomeRunning   = "running"
	OutcomeFailed    = "failed"
	OutcomeSucceeded = "succeeded"
	OutcomeWaiting   = "waiting"
	// OutcomeStopped: a person stopped the run; neither a success nor a failure of the data set.
	OutcomeStopped = "stopped"
	// OutcomeSubjectNotReady: the first slot passed while the backup waited for its subject, which had never been
	// Ready; nothing ran, so neither a success nor a failure.
	OutcomeSubjectNotReady = "subject-not-ready"
)

// EngineProcedure is the engine that runs a data set: a procedure the coordinator runs step by step.
const EngineProcedure = "procedure"

// ErrNoProcedureRun says that a Restore names no DataSet and no point: nothing runs it.
var ErrNoProcedureRun = errors.New("no procedure Restore")

// Trigger is why a run started: a tier's schedule slot (By "schedule"), a tier's restore-test rule ("rule"), a change
// test of a procedure's new content digest ("change", with Digest), or a person's request ("person"), with the slot or the person and their reason when the platform records them. Rule is the
// tier rule a scheduled run records (its tier, cadence and, for a restore test, rule number and selection); nil for a
// person's run.
type Trigger struct {
	By     string
	Slot   *metav1.Time
	Person string
	Reason string
	Rule   *api.RunSchedule
	Digest string
}

// RunStep is one step of a run as the platform records it: its phase (Capture, Seal; Fetch, Target, Restore, Verify,
// Switch, Finish), its number in the run, its state and message, and for a procedure step the attempt and Job that ran
// it, its frozen definition's digest and what it produced. A step the platform names only by its place has Label "".
type RunStep struct {
	Phase, Key, Label string
	Number            int
	Index, Attempt    int
	State, Job        string
	Message           string
	Digest            string
	Outputs           map[string]string
	Started, Finished *metav1.Time
	// Reason is a failed step's class in the failure catalog and Explanation its plain wording, nil for a class the
	// catalog does not know.
	Reason      string
	Explanation *failure.Explanation
	// Attempts are the Pods that ran the step, as the platform recorded them.
	Attempts []api.Attempt
}

// Run is one backup, restore test or restore, from its Backup or Restore object: what it is, why it started, what it
// left and its steps, and the object itself (Object) for the person who wants the source.
type Run struct {
	Cluster, Namespace, Name, UID string
	// Resource is the object behind the run: "Backup" or "Restore".
	Resource string
	Kind     string
	Engine   string
	DataSet  string
	Mode     string
	Phase    string
	Outcome  string
	// Message is the run's own last word, verbatim: why it failed, or what it did. Reason is a failed run's class in the
	// failure catalog and Explanation its plain wording, nil for a class the catalog does not know.
	Message     string
	Reason      string
	Explanation *failure.Explanation
	Trigger     Trigger
	// Stop is a person's stop of the run, as admission recorded it; nil while nobody asked for one.
	Stop *api.RunStop
	// Created is when the object was made; Started and Finished what the run reports.
	Created           metav1.Time
	Started, Finished *metav1.Time
	// Point is a backup's sealed point; RequestedPoint a restore's.
	Point          *Point
	RequestedPoint string
	// Catalog is the digest of the definitions a procedure backup froze at its start.
	Catalog string
	Steps   []RunStep
	Object  map[string]any
}

// Point is a sealed recovery point: its ID (the manifest's SHA-256), its repository run and its plaintext size.
type Point struct {
	ID, Run string
	Bytes   int64
}

// When is the run's start, or its creation before it started.
func (r Run) When() metav1.Time {
	if r.Started != nil {
		return *r.Started
	}
	return r.Created
}

// Running is the step that runs now, or nil.
func (r Run) Running() *RunStep {
	for i := range r.Steps {
		if r.Steps[i].State == api.Running || r.Steps[i].State == "Released" || r.Steps[i].State == "Prepared" {
			return &r.Steps[i]
		}
	}
	return nil
}

// FailedStep is the step that failed, or nil.
func (r Run) FailedStep() *RunStep {
	for i := range r.Steps {
		if r.Steps[i].State == api.Failed {
			return &r.Steps[i]
		}
	}
	return nil
}

// BackupRun projects a caller-visible Backup of a procedure-bound DataSet.
func BackupRun(o *unstructured.Unstructured, cluster string) (Run, error) {
	var spec struct {
		DataSetRef struct {
			Name string `json:"name"`
		} `json:"dataSetRef"`
		Trigger     string           `json:"trigger"`
		RequestedBy string           `json:"requestedBy"`
		Reason      string           `json:"reason"`
		Schedule    *api.RunSchedule `json:"schedule"`
		Stop        *api.RunStop     `json:"stop"`
		ChangeTest  *api.ChangeTest  `json:"changeTest"`
	}
	var st struct {
		Phase      string       `json:"phase"`
		Message    string       `json:"message"`
		Reason     string       `json:"reason"`
		Catalog    string       `json:"catalog"`
		StartedAt  *metav1.Time `json:"startedAt"`
		FinishedAt *metav1.Time `json:"finishedAt"`
		Point      *struct {
			ID    string `json:"id"`
			Run   string `json:"run"`
			Bytes int64  `json:"bytes"`
		} `json:"point"`
		Steps []struct {
			Index      int               `json:"index"`
			Phase      string            `json:"phase"`
			Attempt    int               `json:"attempt"`
			State      string            `json:"state"`
			Job        string            `json:"job"`
			Digest     string            `json:"digest"`
			Outputs    map[string]string `json:"outputs"`
			Message    string            `json:"message"`
			Reason     string            `json:"reason"`
			StartedAt  *metav1.Time      `json:"startedAt"`
			FinishedAt *metav1.Time      `json:"finishedAt"`
			Attempts   []api.Attempt     `json:"attempts"`
		} `json:"steps"`
	}
	if err := api.Decode(o.Object, &spec, "spec"); err != nil {
		return Run{}, err
	}
	if err := api.Decode(o.Object, &st, "status"); err != nil {
		return Run{}, err
	}
	r := Run{Cluster: cluster, Namespace: o.GetNamespace(), Name: o.GetName(), UID: string(o.GetUID()), Resource: "Backup", Kind: RunBackup,
		Engine: EngineProcedure, DataSet: spec.DataSetRef.Name, Phase: st.Phase, Message: st.Message, Catalog: st.Catalog,
		Reason: st.Reason, Explanation: explain(st.Reason),
		Created: o.GetCreationTimestamp(), Started: st.StartedAt, Finished: st.FinishedAt, Object: o.Object}
	if st.Point != nil {
		r.Point = &Point{st.Point.ID, st.Point.Run, st.Point.Bytes}
	}
	r.Stop = spec.Stop
	r.Trigger = Trigger{By: "person", Person: spec.RequestedBy, Reason: spec.Reason}
	if spec.Trigger == "schedule" {
		r.Trigger = Trigger{By: "schedule", Rule: spec.Schedule}
		if spec.Schedule != nil {
			r.Trigger.Slot = &spec.Schedule.Slot
		}
	}
	if spec.ChangeTest != nil {
		r.Trigger = Trigger{By: "change", Digest: spec.ChangeTest.Digest}
	}
	for _, s := range st.Steps {
		step := RunStep{Index: s.Index, Attempt: s.Attempt, State: s.State, Job: s.Job, Digest: s.Digest, Outputs: s.Outputs, Message: s.Message,
			Started: s.StartedAt, Finished: s.FinishedAt, Reason: s.Reason, Explanation: explain(s.Reason), Attempts: s.Attempts}
		switch s.Phase {
		case "capture":
			step.Phase, step.Key = "Capture", fmt.Sprintf("capture-%d", s.Index)
		case "seal":
			step.Phase, step.Key, step.Label = "Seal", "seal", "Seal the point"
		default:
			step.Phase, step.Key = titled(s.Phase), fmt.Sprintf("%s-%d", s.Phase, s.Index)
		}
		r.Steps = append(r.Steps, step)
	}
	r.Outcome = backupOutcome(st.Phase)
	number(r.Steps)
	return r, nil
}

// RestoreRun projects a caller-visible Restore with its object, for its page.
func RestoreRun(o *unstructured.Unstructured, cluster string) (Run, error) {
	view, ok, err := restoreView(o, cluster)
	if err != nil {
		return Run{}, err
	}
	if !ok {
		return Run{}, ErrNoProcedureRun
	}
	r := view.Run(cluster)
	r.Object = o.Object
	return r, nil
}

// Run is the restore as a run: a restore test when its mode is `drill`, a restore otherwise.
func (view Restore) Run(cluster string) Run {
	r := Run{Cluster: cluster, Namespace: view.Namespace, Name: view.Name, UID: view.UID, Resource: "Restore", Kind: RunRestore,
		Engine: EngineProcedure, DataSet: view.DataSet, Mode: view.Mode, Phase: view.Phase, Created: view.Created,
		RequestedPoint: view.RequestedPoint}
	if view.Mode == api.ModeDrill {
		r.Kind = RunTest
	}
	r.Stop = view.Stop
	r.Trigger = Trigger{By: "person", Person: view.RequestedBy, Reason: view.Reason}
	if view.Schedule != nil {
		r.Trigger = Trigger{By: "rule", Slot: &view.Schedule.Slot, Rule: view.Schedule}
	}
	if view.ChangeTest != nil {
		r.Trigger = Trigger{By: "change", Digest: view.ChangeTest.Digest}
	}
	for _, s := range view.Steps {
		step := RunStep{Key: s.Name, State: s.State, Message: s.Message, Started: s.Started, Finished: s.Finished,
			Reason: s.Reason, Explanation: s.Explanation, Attempts: s.Attempts}
		step.Phase, step.Label, step.Index = restorePhase(s.Name)
		r.Steps = append(r.Steps, step)
		if s.Started != nil && (r.Started == nil || s.Started.Before(r.Started)) {
			r.Started = s.Started
		}
	}
	if view.Outcome.Status == metav1.ConditionFalse {
		r.Message = cmp.Or(view.Outcome.Message, view.Outcome.Reason)
		r.Reason, r.Explanation = view.Outcome.Reason, view.Explanation
	} else if failed := r.FailedStep(); failed != nil {
		r.Message = failed.Message
	}
	r.Outcome = restoreOutcome(view)
	if r.Outcome == OutcomeSucceeded || r.Outcome == OutcomeFailed || r.Outcome == OutcomeStopped {
		for _, s := range r.Steps {
			if s.Finished != nil && (r.Finished == nil || s.Finished.After(r.Finished.Time)) {
				r.Finished = s.Finished
			}
		}
	}
	number(r.Steps)
	return r
}

// restorePhase is the phase, plain name and index of a restore's step as the platform names it: fetch, target,
// restore-<n>, verify-<n>.
func restorePhase(name string) (phase, label string, index int) {
	kind, n, numbered := strings.Cut(name, "-")
	if numbered {
		index, _ = strconv.Atoi(n)
	}
	switch kind {
	case "fetch":
		return "Fetch", "Fetch and check the point", index
	case "target":
		return "Target", "Start the target", index
	case "restore":
		return "Restore", "", index
	case "verify":
		return "Verify", "", index
	}
	return titled(kind), "", index
}

// number gives the steps their numbers in the run, in order.
func number(steps []RunStep) {
	for i := range steps {
		steps[i].Number = i + 1
	}
}

func titled(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func backupOutcome(phase string) string {
	switch phase {
	case api.RunSucceeded:
		return OutcomeSucceeded
	case api.RunFailed:
		return OutcomeFailed
	case api.RunStopped:
		return OutcomeStopped
	case api.RunSubjectNotReady:
		return OutcomeSubjectNotReady
	case "":
		return OutcomeWaiting
	}
	return OutcomeRunning
}

func restoreOutcome(r Restore) string {
	switch {
	case r.Phase == api.RunStopped:
		return OutcomeStopped
	case r.Outcome.Status == metav1.ConditionFalse, r.Phase == api.Failed, r.Phase == api.RestoreAborted:
		return OutcomeFailed
	case r.Outcome.Status == metav1.ConditionTrue, r.Phase == api.Succeeded,
		// a restore test or a copy beside the live data ends when it is verified
		r.Phase == api.RestoreVerified:
		return OutcomeSucceeded
	case r.Phase == "" || r.Phase == api.RestorePending:
		return OutcomeWaiting
	}
	return OutcomeRunning
}
