package switchover

import (
	"fmt"
	"os"
	"strings"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// The kinds of a step (StepKind): a check only reads, waits and reports; a change may change something.
const (
	KindCheck  = "check"
	KindChange = "change"
)

// StepKind is whether a step only checks (KindCheck) or may change something (KindChange): its kind when the plan
// gives one; otherwise a check for an action step whose action is readOnly and has no undo and for a procedure step of
// the action verify, and a change for every other step.
func StepKind(b *Bundle, s v1alpha2.SwitchoverPlanStep) string {
	if s.Kind != "" {
		return s.Kind
	}
	switch s.Type {
	case "action":
		if a := b.Actions[s.ActionRef]; a != nil && a.Spec.ReadOnly && a.Spec.Undo == nil {
			return KindCheck
		}
	case "procedure":
		if s.Action == "verify" {
			return KindCheck
		}
	}
	return KindChange
}

// kindProblems are the reasons a step the plan marks as a check may change something.
func kindProblems(b *Bundle, s v1alpha2.SwitchoverPlanStep) []string {
	if s.Kind != KindCheck {
		return nil
	}
	switch s.Type {
	case "action":
		if a := b.Actions[s.ActionRef]; a != nil && a.Spec.Undo != nil {
			return []string{fmt.Sprintf("kind check: action %s has an undo", a.Name)}
		}
	case "procedure":
		if s.Action == "restore" {
			return []string{"kind check: a procedure step of the action restore changes the target"}
		}
	case "data", "backup", "confirm", "reset":
		return []string{fmt.Sprintf("kind check: a %s step changes something", s.Type)}
	}
	return nil
}

// stepFailure is the error of a step that ran and failed, which the journal records as Failed: what a run with
// --keep-going goes on past when the step is a check.
type stepFailure struct{ err error }

func (f *stepFailure) Error() string { return f.err.Error() }
func (f *stepFailure) Unwrap() error { return f.err }

// keptGoing is what a run with --keep-going has gone on past in this command: the checks that failed, the checks it
// left out because they take a binding from a step that failed or was left out (why, by step), and the step that may
// change something before which it stopped.
type keptGoing struct {
	failed  []StepRef
	left    []StepRef
	why     map[StepRef]string
	stopped *StepRef
}

func (k *keptGoing) any() bool { return len(k.failed) > 0 }

// error is the run's error once it went on past failed checks: every failure, every check left out, and where it stopped.
func (k *keptGoing) error() error {
	var failed, left []string
	for _, ref := range k.failed {
		failed = append(failed, ref.String())
	}
	msg := fmt.Sprintf("%d %s failed: %s", len(failed), map[bool]string{true: "check", false: "checks"}[len(failed) == 1], strings.Join(failed, ", "))
	for _, ref := range k.left {
		left = append(left, fmt.Sprintf("%s (%s)", ref, k.why[ref]))
	}
	if len(left) > 0 {
		msg += "; not run: " + strings.Join(left, ", ")
	}
	if k.stopped != nil {
		msg += fmt.Sprintf("; the run stopped before %s, which may change something", k.stopped)
	}
	return fmt.Errorf("%s: run again with the same --in once they are fixed", msg)
}

// takesFromFailed says why a check cannot run after the failures so far: it binds a plan binding that comes from the
// output of a step that failed or was left out in this command, which the run does not hold and which is not one of
// the step's optional bindings. Empty when it takes nothing from them.
func (e *Engine) takesFromFailed(s v1alpha2.SwitchoverPlanStep) string {
	var action *v1alpha2.SwitchoverAction
	if s.Type == "action" {
		action = e.o.Bundle.Actions[s.ActionRef]
	}
	for _, own := range sortedKeys(s.Bind) {
		planName := s.Bind[own]
		if _, held := e.bindings[planName]; held {
			continue
		}
		if action != nil && action.Spec.Bindings[own].Optional {
			continue
		}
		for _, bd := range e.o.Bundle.Plan.Spec.Bindings {
			if bd.Name != planName || bd.From == nil {
				continue
			}
			from := StepRef{bd.From.Phase, bd.From.Step}
			switch {
			case containsRef(e.kept.failed, from):
				return fmt.Sprintf("it takes the binding %s from %s, which failed", planName, from)
			case containsRef(e.kept.left, from):
				return fmt.Sprintf("it takes the binding %s from %s, which did not run", planName, from)
			}
		}
	}
	return ""
}

func containsRef(refs []StepRef, ref StepRef) bool {
	for _, r := range refs {
		if r == ref {
			return true
		}
	}
	return false
}

// StepFailure is a step the journal records as failed: its error and where its output lies.
type StepFailure struct {
	// Step is <phase>.<step>.
	Step  string
	Error string
	// Log is the step's log (an action step's) or its directory in the run's (any other step's, whose procedure
	// replay keeps its logs there); empty when the step left neither.
	Log string
}

// Failures are the steps the journal records as failed, in the order of the journal.
func (e *Engine) Failures() []StepFailure {
	var out []StepFailure
	for _, p := range e.Journal.Phases {
		for _, rec := range p.Steps {
			if rec.State != Failed {
				continue
			}
			ref := StepRef{p.Name, rec.Name}
			log := e.StepDir(ref)
			if rec.Type == "action" {
				log = e.logPath(ref, "run")
			}
			if _, err := os.Stat(log); err != nil {
				log = ""
			}
			out = append(out, StepFailure{Step: ref.String(), Error: rec.Error, Log: log})
		}
	}
	return out
}
