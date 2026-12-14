package switchover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

// Options are what a run needs besides its plan.
type Options struct {
	Bundle *Bundle
	// Dir is the run's private directory (--in), on an encrypted disk: the journal, each step's work directory and
	// standard error, and the records of their undo lie there.
	Dir string
	// Until is the last phase a run takes; verify when empty.
	Until string
	// Build is this program's Yoink! build (its version), which the journal records for each command that runs it
	// (Journal.Builds).
	Build string
	// Bind are the plan's bindings given at run time: each a directory of key files (--bind <binding>=<dir>).
	Bind map[string]string
	// Engine runs the steps' containers; Bundles are OCI layouts of the recovery bundle, tried before any registry.
	Engine  replay.Engine
	Bundles []string
	Out     io.Writer
	Err     io.Writer
	// Confirm asks a person at each confirmation point; Person is who the journal records as confirming.
	Confirm Confirmer
	Person  string
	Now     func() time.Time
	// Resolve says, for a step the journal shows as interrupted that has neither a check nor is idempotent, whether
	// it took effect (done) or is to run again (redo), by <phase>.<step>.
	Resolve map[string]string
	// AcceptPlanChange lets a resumed run take a plan that changed in phases it has not started.
	AcceptPlanChange bool
	// KeepGoing lets Run go on past a failed check (StepKind): it runs the checks after it, leaves out one that takes a
	// binding from a step that failed, stops before the next step that may change something, and ends Failed with an
	// error that names every failure. A step that may change something still ends the run when it fails.
	KeepGoing bool
	// Command is the command the run is opened for: run (or empty), rerun, rollback, retire, discard or abandon. A rollback and
	// a discard run no step of the run again, so they may take a plan that changed in steps that completed (checkPlan);
	// an abandon runs no step at all and takes the plan of the run's name as it is.
	Command string
	// Procedures runs procedure, data and backup steps; nil refuses them.
	Procedures StepRunner
	// Leases takes, renews and gives back the run's lease in a cluster; nil takes none.
	Leases LeaseKeeper
	// LeaseRenewEvery is how often a command renews the leases it holds while it runs; DefaultLeaseRenewEvery when
	// zero.
	LeaseRenewEvery time.Duration
	// Reachable says whether the cluster of an API binding answers; nil probes its /readyz (tests replace it).
	Reachable func(ctx context.Context, binding string) bool
	// Compat checks that a cluster's platform takes what this program writes there (Compatible); nil checks none.
	Compat CompatChecker
	// Records writes the run's Switchover record while it runs and when a command ends, into the places the plan's
	// records names; nil writes none.
	Records RecordWriter
	// RecordEvery is how often Records writes the record at most while no state changes, and at least while a command
	// goes on; DefaultRecordEvery when zero.
	RecordEvery time.Duration
	// DrillTarget tells whether the target declares itself the plan's drill target (KubernetesDrillTarget), which a
	// rerun requires before it resets anything; nil refuses every rerun.
	DrillTarget DrillTargetChecker
	// Clusters builds the client a step in a cluster (where: target or source) uses; nil: KubernetesClusters.
	Clusters Clusters
	// PollInterval is how often a run looks at what it waits for in a cluster; 3 s when zero.
	PollInterval time.Duration
	// Hook is called at every step boundary with where the run is (started:<step>, done:<step>); an error stops
	// the run there as a killed program would stop, which the tests use.
	Hook func(at string) error
}

// Confirmer asks a person to confirm: it shows the message and what the step names, and returns who confirmed
// once they gave the phrase, or the context's error when the run is interrupted while it waits.
type Confirmer interface {
	Confirm(ctx context.Context, ref, message string, show []string, phrase string) (by string, err error)
}

// The bindings a data step names (bind): the reader credential for the source's repositories, with the keys
// access_key and secret_key, and the source's restore master, with the key master.
const (
	DataReaderBinding = "reader"
	DataMasterBinding = "master"
)

// StepRunner runs the steps that act on a point or on data: procedure, data and backup.
type StepRunner interface {
	RunStep(ctx context.Context, e *Engine, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord) error
}

// ObjectChecker is a StepRunner that checks, before a new run provisions anything, that the point its object restore
// will take restores under the plan's policy, so that a gap in the policy stops the run before it builds the target.
type ObjectChecker interface {
	CheckObjects(ctx context.Context, e *Engine) error
}

// RecordWriter writes a run's Switchover record into a cluster, signed in with a binding's keys.
type RecordWriter interface {
	Write(ctx context.Context, keys map[string]string, r *v1alpha2.Switchover) error
}

// CompatChecker tells whether the platform of the cluster a binding's keys sign in to takes what this program writes:
// false and no error while the cluster has no platform and need is false, an error naming both releases when it is
// incompatible (Compatible).
type CompatChecker interface {
	Check(ctx context.Context, keys map[string]string, need bool) (bool, error)
}

// LeaseKeeper holds a cluster's lease for the run: one run per cluster. Take takes the lease, or takes it over from a
// run that stopped renewing it, which took then names. Renew keeps the lease of a command that runs from expiring and
// fails with ErrLeaseLost once it is no longer the run's.
type LeaseKeeper interface {
	Take(ctx context.Context, binding, runID, holder string) (took string, err error)
	Renew(ctx context.Context, binding, runID string) error
	Release(ctx context.Context, binding, runID string) error
}

// Engine is one run of a plan.
type Engine struct {
	o       Options
	Journal *Journal
	// bindings are where each plan binding's keys are: a directory, or keys held in memory only (a secret output)
	bindings map[string]bindingSource
	images   map[string]string
	leases   map[string]bool
	// compatible are the API bindings whose cluster's platform Compat found compatible
	compatible map[string]bool
	// discarding is a discard's run, whose removesTarget step may prove the target gone (goneWhen)
	discarding bool
	// command is the command that runs (begin) and left the steps it has left, which decide which clusters it checks
	// and leases; noted are the clusters it recorded in the journal's checks.
	command string
	left    []v1alpha2.SwitchoverPlanStep
	noted   map[string]bool
	// keepGoing is Options.KeepGoing for Run; kept is what the run went on past
	keepGoing bool
	kept      keptGoing
	// stepDirs are the directories of steps of a closed attempt whose undo runs now (attemptStepDir), instead of StepDir's
	stepDirs map[StepRef]string
	// live writes the run's record while it runs (noteRecord)
	live *liveRecords
	// beat renews the leases the command holds (takeLease); stopMu guards stop, which ends the command that runs
	// when beat finds a lease lost (guarded)
	beat   *leaseBeat
	stopMu sync.Mutex
	stop   context.CancelCauseFunc
}

type bindingSource struct {
	dir  string
	keys map[string][]byte
}

// Open starts a run in an empty directory or resumes the one its journal records.
func Open(o Options) (*Engine, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Err == nil {
		o.Err = io.Discard
	}
	if info, err := os.Stat(o.Dir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("--in %s is no directory", o.Dir)
	}
	e := &Engine{o: o, bindings: map[string]bindingSource{}, images: map[string]string{}, leases: map[string]bool{}, compatible: map[string]bool{},
		stepDirs: map[StepRef]string{}}
	j, err := ReadJournal(o.Dir)
	switch {
	case errors.Is(err, os.ErrNotExist) && (o.Command == "abandon" || o.Command == "rerun" || o.Command == ReleaseLeaseCommand):
		return nil, fmt.Errorf("--in %s holds no run to %s", o.Dir, o.Command)
	case errors.Is(err, os.ErrNotExist):
		j = &Journal{Version: 1, ID: NewRunID(o.Now()), Mode: o.Bundle.Plan.Spec.Mode, Outcome: Running, Started: o.Now().UTC()}
		j.Builds = []RunBuild{{Build: o.Build, From: o.Now().UTC()}}
		j.Plan.Name, j.Plan.Digest, j.Plan.Phases, j.Plan.Steps = o.Bundle.Plan.Name, o.Bundle.Digest, phaseDigests(o.Bundle), stepDigests(o.Bundle)
		j.Source.Cluster, j.Target.Cluster = o.Bundle.Plan.Spec.Source.Cluster, o.Bundle.Plan.Spec.Target.Cluster
		if err := j.write(o.Dir); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if err := checkPlan(j, o.Bundle, o.AcceptPlanChange, o.Command); err != nil {
			return nil, err
		}
		if last := j.lastBuild(); last != o.Build {
			if last != "" {
				fmt.Fprintf(o.Err, "this program is Yoink! %s; the run's earlier commands ran %s\n", o.Build, last)
			}
			j.Builds = append(j.Builds, RunBuild{Build: o.Build, From: o.Now().UTC()})
			if err := j.write(o.Dir); err != nil {
				return nil, err
			}
		}
	}
	e.Journal = j
	for name, dir := range o.Bind {
		e.bindings[name] = bindingSource{dir: dir}
	}
	return e, nil
}

// checkPlan refuses a plan that is not the journal's, unless the person accepts it and it changed only in what the run
// has not done: phases it has not started, and in a started phase only steps that have not taken effect (pending, or
// failed, unless it is an action a rollback would undo), with the steps that did in the same order. A step that succeeded, was
// skipped, runs or was interrupted keeps its definition, so a resume and a rollback act on what the run recorded. A
// journal without step digests (an older program's) takes no change of a started phase.
//
// A discard and a rollback (command) run none of the run's steps again: they also take a changed definition of a step
// that completed (succeeded or was skipped), and of a failed or an interrupted action with an undo, which the journal
// then records as run under an earlier plan (StepRecord.EarlierPlan), so that a fix of an action's code does not keep
// a run from being cleaned up. A rollback undoes such a failed or interrupted action with the undo the plan now
// defines; it still refuses a change of a step that succeeded whose undo it would run, as that undo would be the
// changed definition's.
func checkPlan(j *Journal, b *Bundle, accept bool, command string) error {
	if j.Plan.Digest == b.Digest {
		return nil
	}
	if j.Plan.Name != b.Plan.Name {
		return fmt.Errorf("the directory holds the run %s of the plan %s, not of %s", j.ID, j.Plan.Name, b.Plan.Name)
	}
	if command == "abandon" || command == ReleaseLeaseCommand {
		// an abandon and a release of the leases run no step: they need the plan's bindings to reach the clusters, and
		// the journal stays the run's
		return nil
	}
	if command == "rerun" {
		return checkRerunPlan(j, b, accept)
	}
	now, steps := phaseDigests(b), stepDigests(b)
	var changed []string
	var earlier []*StepRecord
	for _, phase := range allPhases {
		if unchangedPhase(j, b, now, phase) {
			continue
		}
		p := j.findPhase(phase)
		if p == nil || p.State == Pending {
			changed = append(changed, phase)
			continue
		}
		if j.Plan.Steps == nil {
			return fmt.Errorf("the plan changed in the phase %s, which the run %s started: start a new run instead", phase, j.ID)
		}
		inPhase, ran, err := changedSteps(j, p, b, steps, command)
		if err != nil {
			return err
		}
		changed = append(changed, inPhase...)
		earlier = append(earlier, ran...)
	}
	if !accept && len(earlier) > 0 {
		return fmt.Errorf("the plan changed in %s, which the run %s has not done, or which ran and the %s runs no more or undoes as the plan now defines it: run again with --accept-plan-change to take it", strings.Join(changed, ", "), j.ID, command)
	}
	if !accept {
		return fmt.Errorf("the plan changed in %s, which the run %s has not done: run again with --accept-plan-change to take it", strings.Join(changed, ", "), j.ID)
	}
	for _, rec := range earlier {
		if rec.EarlierPlan == "" {
			rec.EarlierPlan = j.Plan.Digest
		}
	}
	j.Plan.Digest, j.Plan.Phases, j.Plan.Steps = b.Digest, now, steps
	return nil
}

// unchangedPhase tells whether the plan's phase is as the journal records it; a journal of an older program records
// no phase reset, which is unchanged while the plan has no step there.
func unchangedPhase(j *Journal, b *Bundle, now map[string]string, phase string) bool {
	recorded, ok := j.Plan.Phases[phase]
	if !ok && len(PhaseSteps(b.Plan, phase)) == 0 {
		return true
	}
	return now[phase] == recorded
}

// checkRerunPlan refuses, for a rerun, a plan that changed in a step of provision that took effect, as a run does, and
// a plan that changed in the phases the rerun repeats unless the person accepts it: there it refuses only a change of
// a step that succeeded and whose undo the rerun runs, as a rollback does. It changes nothing in the journal: the
// rerun records the plan when it closes the attempt.
func checkRerunPlan(j *Journal, b *Bundle, accept bool) error {
	now, steps := phaseDigests(b), stepDigests(b)
	var changed []string
	for _, phase := range allPhases {
		if unchangedPhase(j, b, now, phase) {
			continue
		}
		p := j.findPhase(phase)
		if p == nil || p.State == Pending {
			changed = append(changed, phase)
			continue
		}
		if j.Plan.Steps == nil {
			return fmt.Errorf("the plan changed in the phase %s, which the run %s started: start a new run instead", phase, j.ID)
		}
		command := "run"
		if slices.Contains(repeatedPhases, phase) {
			command = "rollback"
		}
		inPhase, _, err := changedSteps(j, p, b, steps, command)
		if err != nil {
			return err
		}
		changed = append(changed, inPhase...)
	}
	if len(changed) > 0 && !accept {
		return fmt.Errorf("the plan changed in %s since the run %s last ran: run again with --accept-plan-change to take it", strings.Join(changed, ", "), j.ID)
	}
	return nil
}

// undoable tells whether a step of the run, as the plan now has it or as it ran, is an action a rollback undoes.
func undoable(b *Bundle, j *Journal, phase, name string) bool {
	if !runPhase(phase) {
		// a rollback undoes only the steps of the run's phases (rollbackActions)
		return false
	}
	if s, ok := findStep(b.Plan, StepRef{phase, name}); ok && s.Type == "action" {
		if a := b.Actions[s.ActionRef]; a == nil || a.Spec.Undo != nil {
			return true
		}
	}
	if p := j.findPhase(phase); p != nil {
		if rec := p.findStep(name); rec != nil && rec.Type == "action" && rec.Undo != "" && rec.Undo != "none" {
			return true
		}
	}
	return false
}

// changedSteps are the steps (<phase>.<step>) of a started phase that the plan changed, added or removed, and the records
// of those among them that ran, which a discard or a rollback (command) takes: those that completed, and failed or
// interrupted actions with an undo; an error when one of them took effect otherwise or the steps that did are in
// another order now.
func changedSteps(j *Journal, p *PhaseRecord, b *Bundle, steps map[string]string, command string) ([]string, []*StepRecord, error) {
	var names, done []string
	for _, s := range PhaseSteps(b.Plan, p.Name) {
		names = append(names, s.Name)
	}
	for _, rec := range p.Steps {
		if !slices.Contains(names, rec.Name) {
			names = append(names, rec.Name)
		}
	}
	var changed []string
	var ran []*StepRecord
	for _, name := range names {
		ref := p.Name + "." + name
		state := Pending
		rec := p.findStep(name)
		if rec != nil {
			state = rec.State
		}
		// a failed or an interrupted step may have acted in part and runs again: it has not done what it does
		reruns := state == Failed || state == Interrupted
		if state != Pending && !reruns {
			done = append(done, name)
		}
		if steps[ref] == j.Plan.Steps[ref] {
			continue
		}
		switch {
		case state == Succeeded && command == "rollback" && rec.Type == "action" && undoable(b, j, p.Name, name):
			return nil, nil, fmt.Errorf("the plan changed in the step %s, which succeeded in the run %s and whose undo a rollback would run as the changed plan defines it: roll back with the plan the run ran instead", ref, j.ID)
		case (state == Succeeded || state == Skipped) && (command == "rollback" || command == "discard"):
			ran = append(ran, rec)
		case state != Pending && !reruns:
			return nil, nil, fmt.Errorf("the plan changed in the step %s, which %s in the run %s: start a new run instead", ref, strings.ToLower(state), j.ID)
		case reruns && undoable(b, j, p.Name, name) && (command == "rollback" || command == "discard"):
			// a discard runs it no more, and a rollback undoes it, as it may have acted in part, with the undo the plan
			// now defines: both end the run
			ran = append(ran, rec)
		case reruns && undoable(b, j, p.Name, name):
			// a rerun would act again with the changed definition, and a later rollback would undo with it what the
			// earlier definition may have done in part
			return nil, nil, fmt.Errorf("the plan changed in the step %s, %s action with an undo, in the run %s: start a new run instead", ref, map[string]string{Failed: "a failed", Interrupted: "an interrupted"}[state], j.ID)
		}
		changed = append(changed, ref)
	}
	var order []string
	for _, s := range PhaseSteps(b.Plan, p.Name) {
		if slices.Contains(done, s.Name) {
			order = append(order, s.Name)
		}
	}
	var took []string
	for i := range p.Steps {
		rec := &p.Steps[i]
		// a completed step the plan removed is in no order of the plan's
		removed := steps[p.Name+"."+rec.Name] == "" && slices.Contains(ran, rec)
		if slices.Contains(done, rec.Name) && !removed {
			took = append(took, rec.Name)
		}
	}
	if !slices.Equal(order, took) {
		return nil, nil, fmt.Errorf("the plan reordered the steps of the phase %s that the run %s took: start a new run instead", p.Name, j.ID)
	}
	return changed, ran, nil
}

func (j *Journal) findPhase(name string) *PhaseRecord {
	for i := range j.Phases {
		if j.Phases[i].Name == name {
			return &j.Phases[i]
		}
	}
	return nil
}

// save writes the journal, and the run's record when it is due (noteRecord).
func (e *Engine) save() error {
	if err := e.Journal.write(e.o.Dir); err != nil {
		return err
	}
	e.noteRecord(false)
	return nil
}

func (e *Engine) hook(at string) error {
	if e.o.Hook == nil {
		return nil
	}
	return e.o.Hook(at)
}

// guarded runs a command with a context that ends when the run loses a lease it holds (leaseBeat), and returns the
// lost lease as the command's error then. A command that another one calls (a rerun's run) runs in the caller's.
func (e *Engine) guarded(ctx context.Context, command func(context.Context) error) error {
	e.stopMu.Lock()
	if e.stop != nil {
		e.stopMu.Unlock()
		return command(ctx)
	}
	ctx, stop := context.WithCancelCause(ctx)
	e.stop = stop
	e.stopMu.Unlock()
	defer func() {
		e.stopMu.Lock()
		e.stop = nil
		e.stopMu.Unlock()
		stop(nil)
	}()
	err := command(ctx)
	if cause := context.Cause(ctx); err != nil && errors.Is(cause, ErrLeaseLost) {
		return fmt.Errorf("%w; the command stopped: %v", cause, err)
	}
	return err
}

// loseLease ends the command that runs, as a lost lease means another run may act on the cluster now.
func (e *Engine) loseLease(err error) {
	e.stopMu.Lock()
	defer e.stopMu.Unlock()
	if e.stop != nil {
		e.stop(err)
	}
}

// Run takes the plan's phases in order up to Until, resuming where the journal stopped.
func (e *Engine) Run(ctx context.Context) error {
	return e.guarded(ctx, e.run)
}

func (e *Engine) run(ctx context.Context) error {
	j := e.Journal
	if err := j.refuseAbandoned(); err != nil {
		return err
	}
	if j.Outcome == RolledBack || len(j.Rolled) > 0 {
		return fmt.Errorf("the run %s was rolled back: start a new run in a new directory", j.ID)
	}
	if j.Retired {
		return fmt.Errorf("the run %s retired its source", j.ID)
	}
	if ref := j.earlierPlanStep(); ref != "" {
		return fmt.Errorf("the step %s of the run %s ran under an earlier plan, which a discard or a rollback took: the run goes no further", ref, j.ID)
	}
	until := e.o.Until
	if until == "" {
		until = "verify"
	}
	order := e.runOrder()
	if !slices.Contains(order, until) {
		return fmt.Errorf("--until %s is none of %s", until, strings.Join(order, ", "))
	}
	left := e.stepsLeft(order[:slices.Index(order, until)+1]...)
	for _, a := range j.Attempts {
		if !a.Undone {
			// a rerun stopped before it took back the closed attempt's actions: their undo reaches what they reached
			left = append(left, e.stepsOf()...)
			break
		}
	}
	e.begin("run", left)
	if err := e.restoreProvided(); err != nil {
		return err
	}
	if err := e.undoEarlierAttempts(ctx); err != nil {
		return err
	}
	// a target that a step provided is left alone until a step reaches it: the run's next step may be what makes it
	// reachable (takeLeases)
	var next *v1alpha2.SwitchoverPlanStep
	if len(e.left) > 0 {
		next = &e.left[0]
	}
	if err := e.takeLeases(ctx, next); err != nil {
		return err
	}
	if checker, ok := e.o.Procedures.(ObjectChecker); ok && e.Journal.findPhase("provision") == nil {
		// a new run: nothing is built yet, so a point the object restore would refuse costs nothing but this check
		if err := checker.CheckObjects(ctx, e); err != nil {
			j.Outcome = Failed
			_ = e.save()
			return fmt.Errorf("before provision: %w", err)
		}
	}
	j.Outcome = Running
	e.keepGoing = e.o.KeepGoing
	for _, phase := range order {
		steps := PhaseSteps(e.o.Bundle.Plan, phase)
		if steps != nil || phase != "freeze" {
			if err := e.runPhase(ctx, phase, steps); err != nil {
				return err
			}
		}
		if phase == until {
			break
		}
	}
	if e.kept.any() {
		j.Outcome = Failed
		_ = e.save()
		return e.kept.error()
	}
	if until == "verify" {
		j.Outcome = Succeeded
		end := e.o.Now().UTC()
		j.Ended = &end
		e.noteRecord(true)
		e.releaseLeases(ctx)
	} else {
		j.Outcome = Stopped
	}
	return e.save()
}

// builtInConfirmation reports whether the engine asks before the phase's step i whatever the plan says: before the
// first step of freeze (the first write to the source), retire and discard (BuiltInConfirmations). Any other step asks
// only as its confirm says.
func builtInConfirmation(phase string, i int) bool {
	return i == 0 && (phase == "freeze" || phase == "retire" || phase == "discard")
}

func (e *Engine) runPhase(ctx context.Context, phase string, steps []v1alpha2.SwitchoverPlanStep) error {
	p := e.Journal.phase(phase)
	if p.State == Succeeded {
		return nil
	}
	p.State = Running
	if err := e.save(); err != nil {
		return err
	}
	failed := false
	for i, s := range steps {
		ref := StepRef{phase, s.Name}
		if e.kept.any() && !e.completed(p, s.Name) {
			if StepKind(e.o.Bundle, s) == KindChange {
				e.kept.stopped = &ref
				if len(p.Steps) == 0 {
					// the phase has not started
					p.State = Pending
				} else {
					p.State = Failed
				}
				e.Journal.Outcome = Failed
				_ = e.save()
				return e.kept.error()
			}
			if why := e.takesFromFailed(s); why != "" {
				fmt.Fprintf(e.o.Out, "%s: not run: %s\n", ref, why)
				e.kept.left = append(e.kept.left, ref)
				if e.kept.why == nil {
					e.kept.why = map[StepRef]string{}
				}
				e.kept.why[ref] = why
				failed = true
				continue
			}
		}
		builtIn := builtInConfirmation(phase, i)
		err := ctx.Err()
		if err == nil {
			err = e.runStep(ctx, ref, s, builtIn)
		}
		if err == nil {
			continue
		}
		if errors.Is(err, errInterrupted) {
			p.State, e.Journal.Outcome = Failed, Failed
			return err
		}
		if ctx.Err() != nil {
			// a signal (Ctrl-C, SIGTERM) stopped the run: no failure of the step, which resumes by its action's rules
			p.State, e.Journal.Outcome = Interrupted, Interrupted
			if err := e.save(); err != nil {
				return err
			}
			return fmt.Errorf("%s: interrupted: run again with the same --in to resume", ref)
		}
		var ran *stepFailure
		if e.keepGoing && errors.As(err, &ran) && StepKind(e.o.Bundle, s) == KindCheck {
			fmt.Fprintf(e.o.Out, "%s: failed, and the run goes on with the checks after it (--keep-going): %v\n", ref, err)
			e.kept.failed = append(e.kept.failed, ref)
			failed = true
			if err := e.save(); err != nil {
				return err
			}
			continue
		}
		p.State, e.Journal.Outcome = Failed, Failed
		_ = e.save()
		return fmt.Errorf("%s: %w", ref, err)
	}
	if failed {
		p.State = Failed
		return e.save()
	}
	p.State = Succeeded
	return e.save()
}

// completed tells whether the journal records a step of the phase as succeeded or skipped.
func (e *Engine) completed(p *PhaseRecord, name string) bool {
	rec := p.findStep(name)
	return rec != nil && (rec.State == Succeeded || rec.State == Skipped)
}

func (e *Engine) runStep(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, builtIn bool) error {
	p := e.Journal.phase(ref.Phase)
	rec := p.step(s.Name, s.Type)
	rec.Action = s.ActionRef
	if rec.State == Succeeded || rec.State == Skipped {
		if err := e.restoreOutputs(ref, s, rec); err != nil {
			return err
		}
		if rec.State == Succeeded && s.Confirm == "after" {
			// a run interrupted while it waited for the confirmation after the step asks for it again
			return e.confirm(ctx, ref, "after", fmt.Sprintf("%s ran. Go on?", ref), s.Show, s.Phrase, rec)
		}
		return nil
	}
	if ctx.Err() != nil {
		// the command was interrupted, or lost a lease it holds, between two steps: the next one does not start
		return context.Cause(ctx)
	}
	if skip, why := e.skipped(ctx, s); skip {
		rec.State, rec.Error = Skipped, why
		fmt.Fprintf(e.o.Out, "%s: skipped, %s\n", ref, why)
		return e.save()
	}
	if rec.State == Running || rec.State == Interrupted {
		done, err := e.resume(ctx, ref, s, rec)
		if err != nil {
			return err
		}
		if done {
			return e.finish(ctx, ref, s, rec)
		}
	}
	if s.Type == "confirm" {
		if err := e.confirm(ctx, ref, "step", s.Message, s.Show, s.Phrase, rec); err != nil {
			return err
		}
		rec.State = Succeeded
		return e.save()
	}
	if s.Confirm == "before" || builtIn {
		message := fmt.Sprintf("Run %s (%s)?", ref, runs(e.o.Bundle, s))
		if err := e.confirm(ctx, ref, "before", message, s.Show, s.Phrase, rec); err != nil {
			return err
		}
	}
	rec.State, rec.Error, rec.Reason, rec.Message = Running, "", "", ""
	rec.Attempts = append(rec.Attempts, Attempt{Kind: "run", Started: e.o.Now().UTC()})
	if err := e.save(); err != nil {
		return err
	}
	if err := e.hook("started:" + ref.String()); err != nil {
		return errInterrupted
	}
	fmt.Fprintf(e.o.Out, "%s: %s\n", ref, runs(e.o.Bundle, s))
	var err error
	switch s.Type {
	case "action":
		err = e.action(ctx, ref, s, rec, "run")
	default:
		spec := e.o.Bundle.Plan.Spec
		switch {
		case e.o.Procedures == nil:
			err = fmt.Errorf("this program runs no %s step here", s.Type)
		case writesIn(spec, s) != "":
			// the target's lease too, when a step provided its binding after the run's start
			if err = e.takeLeases(ctx, &s); err == nil {
				err = e.checkCompat(ctx, writesIn(spec, s), true)
			}
		}
		if err == nil && e.o.Procedures != nil {
			err = e.o.Procedures.RunStep(ctx, e, ref, s, rec)
		}
	}
	end := e.o.Now().UTC()
	rec.Attempts[len(rec.Attempts)-1].Ended = &end
	if err != nil && ctx.Err() != nil {
		rec.State, rec.Error = Interrupted, ""
		return err
	}
	if err != nil {
		rec.State, rec.Error = Failed, err.Error()
		if s.OnFailure == "continue" {
			fmt.Fprintf(e.o.Out, "%s failed, and the plan goes on: %v\n", ref, err)
			return e.save()
		}
		return &stepFailure{err}
	}
	if err := e.hook("done:" + ref.String()); err != nil {
		return errInterrupted
	}
	return e.finish(ctx, ref, s, rec)
}

func (e *Engine) finish(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord) error {
	if s.Type == "action" {
		if err := e.collectOutputs(ref, s, rec); err != nil {
			rec.State, rec.Error = Failed, err.Error()
			return &stepFailure{err}
		}
	}
	rec.State = Succeeded
	rec.Undo = undo(e.o.Bundle, s)
	if err := e.save(); err != nil {
		return err
	}
	if rec.Reason != "" {
		fmt.Fprintf(e.o.Out, "%s: succeeded, %s\n", ref, rec.Message)
	}
	if s.Confirm == "after" {
		message := fmt.Sprintf("%s ran. Go on?", ref)
		if err := e.confirm(ctx, ref, "after", message, s.Show, s.Phrase, rec); err != nil {
			return err
		}
		return e.save()
	}
	_ = ctx
	return nil
}

// resume decides what to do with a step the journal shows as running or interrupted: the program stopped inside it. A check that
// passes says it is done; an idempotent action runs again; otherwise the person says (Resolve).
func (e *Engine) resume(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord) (bool, error) {
	if s.Type == "action" {
		action := e.o.Bundle.Actions[s.ActionRef]
		if action != nil && action.Spec.Check != nil {
			rec.Attempts = append(rec.Attempts, Attempt{Kind: "check", Started: e.o.Now().UTC()})
			if err := e.action(ctx, ref, s, rec, "check"); err == nil {
				fmt.Fprintf(e.o.Out, "%s: its check says it is done\n", ref)
				return true, nil
			}
			return false, nil
		}
		if action != nil && action.Spec.Idempotent {
			return false, nil
		}
	} else if s.Type != "confirm" {
		// a procedure, data or backup step resumes through its own idempotence: the object restore skips what
		// exists, a data restore and a backup are found again by the names the run gave them
		return false, nil
	}
	switch e.o.Resolve[ref.String()] {
	case "done":
		return true, nil
	case "redo":
		return false, nil
	}
	return false, fmt.Errorf("%s was interrupted, and it can neither check whether it took effect nor run twice: look, then run again with --resolve %s=done or =redo", ref, ref)
}

// skipped tells whether a step's condition leaves it out.
func (e *Engine) skipped(ctx context.Context, s v1alpha2.SwitchoverPlanStep) (bool, string) {
	if s.When == "" {
		return false, ""
	}
	reachable := e.sourceReachable(ctx)
	if s.When == "sourceReachable" && !reachable {
		return true, "the source is unreachable"
	}
	if s.When == "sourceUnreachable" && reachable {
		return true, "the source is reachable"
	}
	return false, ""
}

func (e *Engine) sourceReachable(ctx context.Context) bool {
	name := e.o.Bundle.Plan.Spec.Source.APIBinding
	src, ok := e.bindings[name]
	if name == "" || !ok {
		return false
	}
	return reachable(ctx, src)
}

func (e *Engine) confirm(ctx context.Context, ref StepRef, point, message string, show []string, phrase string, rec *StepRecord) error {
	for _, c := range rec.Confirmation {
		if c.Point == point {
			return nil
		}
	}
	if phrase == "" {
		phrase = e.Journal.ID
	}
	if e.o.Confirm == nil {
		return fmt.Errorf("%s waits for a confirmation, and no person can give one here", ref)
	}
	var lines []string
	for _, name := range show {
		lines = append(lines, name+": "+e.output(name))
	}
	by, err := e.o.Confirm.Confirm(ctx, ref.String(), message, lines, phrase)
	if err != nil {
		return err
	}
	rec.Confirmation = append(rec.Confirmation, Confirmation{Point: point, By: by, At: e.o.Now().UTC(), Phrase: phrase})
	return e.save()
}

// output is a step's output as <phase>.<step>.<output> or <step>.<output> names it, for a confirmation to show.
func (e *Engine) output(name string) string {
	parts := strings.Split(name, ".")
	for _, p := range e.Journal.Phases {
		for _, s := range p.Steps {
			if len(parts) == 2 && s.Name == parts[0] {
				return s.Outputs[parts[1]]
			}
			if len(parts) == 3 && p.Name == parts[0] && s.Name == parts[1] {
				return s.Outputs[parts[2]]
			}
		}
	}
	return "(none)"
}

// Rollback takes back what ran, newest first, through each step's undo, then runs the plan's rollback steps.
func (e *Engine) Rollback(ctx context.Context) error {
	return e.guarded(ctx, e.rollback)
}

func (e *Engine) rollback(ctx context.Context) error {
	j := e.Journal
	if err := j.refuseAbandoned(); err != nil {
		return err
	}
	if j.Retired {
		return fmt.Errorf("the run %s retired its source: there is nothing to go back to", j.ID)
	}
	actions := e.rollbackActions()
	left := e.stepsLeft("rollback")
	for _, a := range actions {
		if a.hasUndo {
			left = append(left, a.step)
		}
	}
	e.begin("rollback", left)
	if err := e.restoreProvided(); err != nil {
		return err
	}
	for _, a := range actions {
		ref, rec := a.ref, a.record
		if !a.hasUndo {
			fmt.Fprintf(e.o.Out, "%s: no undo, left as it is\n", ref)
			continue
		}
		if rec.EarlierPlan != "" {
			fmt.Fprintf(e.o.Out, "%s: undo, as the plan now defines it: the step %s under the earlier plan %s\n", ref, strings.ToLower(rec.State), rec.EarlierPlan)
		} else {
			fmt.Fprintf(e.o.Out, "%s: undo\n", ref)
		}
		rec.Attempts = append(rec.Attempts, Attempt{Kind: "undo", Started: e.o.Now().UTC()})
		if err := e.save(); err != nil {
			return err
		}
		if err := e.action(ctx, ref, a.step, rec, "undo"); err != nil {
			return fmt.Errorf("%s: its undo: %w", ref, err)
		}
		rec.State = Undone
		j.Rolled = append(j.Rolled, ref.String())
		if err := e.save(); err != nil {
			return err
		}
	}
	if steps := PhaseSteps(e.o.Bundle.Plan, "rollback"); len(steps) > 0 {
		if err := e.runPhase(ctx, "rollback", steps); err != nil {
			return err
		}
	}
	j.Outcome = RolledBack
	end := e.o.Now().UTC()
	j.Ended = &end
	if len(j.Rolled) == 0 {
		j.Rolled = []string{}
	}
	e.noteRecord(true)
	e.releaseLeases(ctx)
	return e.save()
}

// Discarded is the outcome of a fresh run whose target was removed instead of taking over.
const Discarded = "Discarded"

// Retire runs the plan's retire steps, which remove the source: only after the run succeeded, never after a
// rollback, and in adopt mode only once the run froze the source. It is never part of Run.
func (e *Engine) Retire(ctx context.Context) error {
	return e.guarded(ctx, e.retire)
}

func (e *Engine) retire(ctx context.Context) error {
	j := e.Journal
	switch {
	case j.Abandonment != nil:
		return j.refuseAbandoned()
	case j.Retired:
		return fmt.Errorf("the run %s retired its source already", j.ID)
	case len(j.Rolled) > 0 || j.Outcome == RolledBack || j.Outcome == Discarded:
		return fmt.Errorf("the run %s ended %s: there is nothing to retire", j.ID, j.Outcome)
	case j.Outcome != Succeeded:
		return fmt.Errorf("the run %s has not succeeded (%s): run it to the end first", j.ID, j.Outcome)
	}
	if j.Mode == "adopt" {
		if p := j.findPhase("freeze"); p == nil || p.State != Succeeded {
			return fmt.Errorf("the run %s did not freeze its source: retiring it now could let it act on what the target took over", j.ID)
		}
	}
	steps := PhaseSteps(e.o.Bundle.Plan, "retire")
	if len(steps) == 0 {
		return fmt.Errorf("the plan has no retire steps")
	}
	e.begin("retire", e.stepsLeft("retire"))
	if err := e.restoreProvided(); err != nil {
		return err
	}
	if err := e.takeLeases(ctx, nil); err != nil {
		return err
	}
	if err := e.runPhase(ctx, "retire", steps); err != nil {
		return err
	}
	j.Retired, j.Outcome = true, Succeeded
	e.noteRecord(true)
	e.releaseLeases(ctx)
	return e.save()
}

// Discard runs a fresh plan's discard steps, which remove the target instead of letting it take over; the source
// was never touched. Never after the source was retired.
func (e *Engine) Discard(ctx context.Context) error {
	return e.guarded(ctx, e.discard)
}

func (e *Engine) discard(ctx context.Context) error {
	j := e.Journal
	if err := j.refuseAbandoned(); err != nil {
		return err
	}
	if j.Mode != "fresh" {
		return fmt.Errorf("only a fresh run discards its target: an adopt target is the source's successor (roll back instead)")
	}
	if j.Retired {
		return fmt.Errorf("the run %s retired its source: its target is all there is", j.ID)
	}
	steps := PhaseSteps(e.o.Bundle.Plan, "discard")
	if len(steps) == 0 {
		return fmt.Errorf("the plan has no discard steps")
	}
	e.discarding = true
	e.begin("discard", e.stepsLeft("discard"))
	if err := e.restoreProvided(); err != nil {
		return err
	}
	if err := e.takeLeases(ctx, nil); err != nil {
		return err
	}
	if err := e.runPhase(ctx, "discard", steps); err != nil {
		return err
	}
	j.Outcome = Discarded
	end := e.o.Now().UTC()
	j.Ended = &end
	e.releaseLeases(ctx)
	return e.save()
}

// takeLeases checks the platform of each cluster whose API binding the run has (once it is found compatible) and holds
// its lease (once): the target's, and the source's while it is reachable. A cluster whose platform is incompatible
// stops the run before anything acts on it. Before a step (step not nil), the target is checked and leased only when that
// step reaches it: a target a step of the run provides may be reachable only after a step between, which never acts
// there (a network route to the new cluster's API).
func (e *Engine) takeLeases(ctx context.Context, step *v1alpha2.SwitchoverPlanStep) error {
	spec := e.o.Bundle.Plan.Spec
	for _, name := range []string{spec.Target.APIBinding, spec.Source.APIBinding} {
		if step != nil && name == spec.Target.APIBinding && !stepReaches(spec, *step, name) {
			continue
		}
		src, ok := e.bindings[name]
		leased := e.leases[name] || e.o.Leases == nil || src.dir == ""
		checked := e.compatible[name] || e.o.Compat == nil
		if name == "" || !ok || leased && checked || name == spec.Target.APIBinding && e.targetRemoved() {
			continue
		}
		// a source no step left reaches needs no platform check; a run still holds its Lease, the mutex of one
		// switchover per source (activate reaches nothing), while discard, retire and rollback leave it alone
		unreached := name == spec.Source.APIBinding && !e.reaches(name)
		if unreached && e.command != "run" {
			e.note(name, "skipped", "no remaining step reaches it")
			continue
		}
		if unreached && leased {
			// This command has no platform check to perform and needs no further lease acquisition.
			continue
		}
		if name == spec.Source.APIBinding && !e.reachable(ctx, name, src) {
			continue
		}
		if unreached {
			if err := e.takeLease(ctx, name, src); err != nil {
				return err
			}
			e.note(name, "leased", "platform not checked: no remaining step reaches it")
			continue
		}
		if name == spec.Target.APIBinding {
			gone, err := e.targetGone(ctx, src)
			if err != nil {
				return err
			}
			if gone {
				continue
			}
		}
		if err := e.checkCompat(ctx, name, false); err != nil {
			return err
		}
		if err := e.takeLease(ctx, name, src); err != nil {
			return err
		}
		e.note(name, "checked", "")
	}
	return nil
}

// takeLease holds the run's Lease in the cluster of an API binding, once.
func (e *Engine) takeLease(ctx context.Context, name string, src bindingSource) error {
	if e.o.Leases == nil || src.dir == "" || e.leases[name] {
		return nil
	}
	took, err := e.o.Leases.Take(ctx, src.dir, e.Journal.ID, e.o.Person)
	if err != nil {
		return fmt.Errorf("the lease in the cluster of %s: %w", name, err)
	}
	if took != "" {
		fmt.Fprintf(e.o.Out, "the lease in the cluster of %s: %s\n", name, took)
	}
	if e.beat == nil {
		e.beat = newLeaseBeat(e.o.Leases, e.Journal.ID, e.o.LeaseRenewEvery, e.o.Err, e.loseLease)
	}
	e.beat.hold(name, src.dir)
	e.leases[name] = true
	e.Journal.Leases = appendOnce(e.Journal.Leases, name)
	return nil
}

// begin starts a command over the steps it has left, whose reach (reaches) decides which clusters it checks and leases.
func (e *Engine) begin(command string, left []v1alpha2.SwitchoverPlanStep) {
	e.command, e.left, e.noted = command, left, map[string]bool{}
}

// stepsLeft are the steps of these phases that have not succeeded or been skipped.
func (e *Engine) stepsLeft(phases ...string) []v1alpha2.SwitchoverPlanStep {
	left := []v1alpha2.SwitchoverPlanStep{}
	for _, phase := range phases {
		p := e.Journal.findPhase(phase)
		for _, s := range PhaseSteps(e.o.Bundle.Plan, phase) {
			if p != nil {
				if rec := p.findStep(s.Name); rec != nil && (rec.State == Succeeded || rec.State == Skipped) {
					continue
				}
			}
			left = append(left, s)
		}
	}
	return left
}

type rollbackAction struct {
	ref     StepRef
	step    v1alpha2.SwitchoverPlanStep
	record  *StepRecord
	hasUndo bool
}

// rollbackActions lists actions in undo order, including those reported as having no undo.
func (e *Engine) rollbackActions() []rollbackAction {
	var actions []rollbackAction
	for pi := len(e.Journal.Phases) - 1; pi >= 0; pi-- {
		p := &e.Journal.Phases[pi]
		if !runPhase(p.Name) {
			continue
		}
		for si := len(p.Steps) - 1; si >= 0; si-- {
			rec := &p.Steps[si]
			if rec.State != Succeeded && rec.State != Running && rec.State != Interrupted && rec.State != Failed {
				continue
			}
			ref := StepRef{p.Name, rec.Name}
			s, ok := findStep(e.o.Bundle.Plan, ref)
			if !ok || s.Type != "action" {
				continue
			}
			action := e.o.Bundle.Actions[s.ActionRef]
			actions = append(actions, rollbackAction{ref, s, rec, action != nil && action.Spec.Undo != nil})
		}
	}
	return actions
}

// writesIn is the API binding of the cluster a step's type writes Yoink!'s own objects in: a backup step's Backups in
// the source, a data step's Restores and imports and a reset step's changes in the target; none for the other types.
func writesIn(spec v1alpha2.SwitchoverPlanSpec, s v1alpha2.SwitchoverPlanStep) string {
	switch s.Type {
	case "backup":
		return spec.Source.APIBinding
	case "data", "reset":
		return spec.Target.APIBinding
	}
	return ""
}

// reaches tells whether a step the command has left reaches the cluster of an API binding: one whose type writes
// there (writesIn), an action that runs as a Pod there, or a step that binds it, as an action or a procedure can write
// anything through what it binds. A confirm step reaches nothing, and neither does its goneWhen, which only reads. A
// command that set no steps (begin) reaches every cluster.
func (e *Engine) reaches(binding string) bool {
	if e.left == nil {
		return true
	}
	for _, s := range e.left {
		if stepReaches(e.o.Bundle.Plan.Spec, s, binding) {
			return true
		}
	}
	return false
}

// stepReaches tells whether a step acts in the cluster of an API binding: it writes there, runs there, or binds it.
func stepReaches(spec v1alpha2.SwitchoverPlanSpec, s v1alpha2.SwitchoverPlanStep, binding string) bool {
	where := map[string]string{"source": spec.Source.APIBinding, "target": spec.Target.APIBinding}
	if writesIn(spec, s) == binding || (s.Where != "" && where[s.Where] == binding) {
		return true
	}
	for _, bound := range s.Bind {
		if bound == binding {
			return true
		}
	}
	return false
}

// note records once per command what it did with the cluster of an API binding (Journal.Checks), and says why it
// skipped one.
func (e *Engine) note(binding, outcome, reason string) {
	if e.command == "" || e.noted[binding] {
		return
	}
	e.noted[binding] = true
	e.Journal.Checks = append(e.Journal.Checks, ClusterCheck{Command: e.command, Binding: binding, Outcome: outcome, Reason: reason, At: e.o.Now().UTC()})
	switch outcome {
	case "skipped":
		fmt.Fprintf(e.o.Out, "%s: the cluster of %s is not checked or leased: %s\n", e.command, binding, reason)
	case "leased":
		fmt.Fprintf(e.o.Out, "%s: the cluster of %s is leased, its %s\n", e.command, binding, reason)
	}
}

// checkCompat checks the platform of the cluster of an API binding once it serves one: need says a step needs the
// platform there now, so its absence is an error too.
func (e *Engine) checkCompat(ctx context.Context, name string, need bool) error {
	if e.o.Compat == nil || name == "" || e.compatible[name] {
		return nil
	}
	keys, err := e.Keys(name)
	if err != nil {
		if need {
			return err
		}
		return nil
	}
	ok, err := e.o.Compat.Check(ctx, keys, need)
	if err != nil {
		return fmt.Errorf("the cluster of %s: %w", name, err)
	}
	e.compatible[name] = ok
	return nil
}

func (e *Engine) releaseLeases(ctx context.Context) {
	if e.o.Leases == nil {
		return
	}
	for _, name := range e.Journal.Leases {
		if _, err := e.releaseLease(ctx, name); err != nil {
			fmt.Fprintf(e.o.Err, "the lease in the cluster of %s stays: %v\n", name, err)
		}
	}
}

// releaseLease gives back the run's lease in the cluster of an API binding (Options.Leases): false when this command
// has no keys of the binding; true when the lease is no longer the run's, given back or gone with a target a discard
// removed.
func (e *Engine) releaseLease(ctx context.Context, name string) (bool, error) {
	if name == e.o.Bundle.Plan.Spec.Target.APIBinding && e.targetRemoved() {
		return true, nil
	}
	src, ok := e.bindings[name]
	if !ok || src.dir == "" {
		return false, nil
	}
	if e.beat != nil {
		e.beat.drop(name)
	}
	if err := e.o.Leases.Release(ctx, src.dir, e.Journal.ID); err != nil {
		return false, err
	}
	return true, nil
}

// targetRemoved tells whether a discard step that removes the target is done: the target cluster, and the run's
// lease in it, no longer exist.
func (e *Engine) targetRemoved() bool {
	if e.Journal.TargetGone != nil {
		return true
	}
	p := e.Journal.findPhase("discard")
	if p == nil {
		return false
	}
	for _, s := range PhaseSteps(e.o.Bundle.Plan, "discard") {
		if !s.RemovesTarget {
			continue
		}
		for _, r := range p.Steps {
			if r.Name == s.Name && r.State == Succeeded {
				return true
			}
		}
	}
	return false
}

func appendOnce(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// reachable says whether the cluster of an API binding answers (Options.Reachable, else its /readyz).
func (e *Engine) reachable(ctx context.Context, name string, src bindingSource) bool {
	if e.o.Reachable != nil {
		return e.o.Reachable(ctx, name)
	}
	return reachable(ctx, src)
}

// targetGone proves, in a discard whose removesTarget step declares goneWhen and has not run yet, that a target whose
// API does not answer no longer exists: the step's gone check runs and exits 0 only on the hosting's positive
// answer. Its output goes into the journal as the evidence (TargetGone), and the run goes on without the target's
// platform check and lease. A reachable target, a discard without a gone check, or a check that exits otherwise is
// no proof: the caller checks and leases the target as always, and an unreachable one fails as before.
func (e *Engine) targetGone(ctx context.Context, src bindingSource) (bool, error) {
	if !e.discarding || e.Journal.TargetGone != nil {
		return e.Journal.TargetGone != nil, nil
	}
	var step *v1alpha2.SwitchoverPlanStep
	for _, s := range PhaseSteps(e.o.Bundle.Plan, "discard") {
		if s.RemovesTarget && s.GoneWhen != nil {
			step = &s
			break
		}
	}
	target := e.o.Bundle.Plan.Spec.Target.APIBinding
	if step == nil || e.reachable(ctx, target, src) {
		return false, nil
	}
	g := step.GoneWhen
	check := v1alpha2.SwitchoverPlanStep{Name: step.Name + "-gone", Type: "action", ActionRef: g.ActionRef, With: g.With, Bind: g.Bind, Network: g.Network}
	ref := StepRef{Phase: "discard", Step: check.Name}
	rec := &StepRecord{Name: check.Name, Type: "action", Action: g.ActionRef, Attempts: []Attempt{{Kind: "run", Started: e.o.Now().UTC()}}}
	var tail evidenceTail
	if err := e.runAction(ctx, ref, check, rec, "run", &tail); err != nil {
		fmt.Fprintf(e.o.Err, "the target does not answer, and %s does not prove it gone: %v\n", check.Name, err)
		return false, nil
	}
	evidence := tail.buf.String()
	e.Journal.TargetGone = &TargetGone{
		Cluster: e.o.Bundle.Plan.Spec.Target.Cluster, Step: step.Name, Action: g.ActionRef, Evidence: evidence, At: e.o.Now().UTC(),
	}
	fmt.Fprintf(e.o.Out, "the target %s does not answer and %s proves it gone: %s\n", e.Journal.TargetGone.Cluster, g.ActionRef, strings.TrimSpace(evidence))
	return true, e.save()
}

// Abandoned is the outcome of a run given up with abandon.
const Abandoned = "Abandoned"

// Abandon gives up a run that cannot go on, such as one whose plan changed in a step that took effect: it gives
// back the leases the run holds, in every cluster, and closes the run, so that no command takes it again. Each lease
// is given back only while this run holds it (LeaseKeeper.Release); one held by another run stays. A lease it cannot
// give back keeps the run open for abandon to run again. It refuses a run with effects an undo has not taken back
// (effects), which rollback or discard take back instead, unless leaveEffects, which the journal records with them.
func (e *Engine) Abandon(ctx context.Context, leaveEffects bool) error {
	j := e.Journal
	switch {
	case j.Abandonment != nil:
		return fmt.Errorf("the run %s was abandoned already", j.ID)
	case j.Retired:
		return fmt.Errorf("the run %s retired its source: it ended and holds no lease", j.ID)
	case j.Outcome == RolledBack || j.Outcome == Discarded:
		return fmt.Errorf("the run %s ended %s: it holds no lease", j.ID, j.Outcome)
	}
	effects := e.effects()
	if len(effects) > 0 && !leaveEffects {
		return fmt.Errorf("the run %s has effects an undo has not taken back: %s; take them back with switchover rollback, or remove a fresh run's target with switchover discard, instead; --leave-effects abandons the run with them", j.ID, strings.Join(effects, ", "))
	}
	if e.o.Leases == nil && len(j.Leases) > 0 {
		return fmt.Errorf("the run %s holds leases in the clusters of %s, which abandon gives back: give a lease namespace", j.ID, strings.Join(j.Leases, ", "))
	}
	if err := e.restoreProvided(); err != nil {
		return err
	}
	var stays []string
	if e.o.Leases != nil {
		stays = e.giveBackLeases(ctx, "abandon")
	}
	if len(stays) > 0 {
		if err := e.save(); err != nil {
			return err
		}
		return fmt.Errorf("the run %s keeps its leases in the clusters of %s: run abandon again once they can be given back", j.ID, strings.Join(stays, "; "))
	}
	now := e.o.Now().UTC()
	j.Abandonment = &Abandonment{By: e.o.Person, At: now}
	if leaveEffects {
		j.Abandonment.LeftEffects = effects
	}
	j.Outcome, j.Ended = Abandoned, &now
	return e.save()
}

// ReleaseLeaseCommand is the command that gives back a run's leases without ending the run (ReleaseLeases).
const ReleaseLeaseCommand = "release-lease"

// ReleaseLeases gives back the leases the run holds, in every cluster whose keys it has, each only while this run
// holds it, and leaves the run as it is: a later command of the run takes them again. It is for a run that stops for
// longer, or whose program can no longer run, so that its clusters are not held until its leases expire. A lease it
// cannot give back is named in its error, and it can run again.
func (e *Engine) ReleaseLeases(ctx context.Context) error {
	if e.o.Leases == nil {
		return errors.New("give a lease namespace: the leases lie there")
	}
	if err := e.restoreProvided(); err != nil {
		return err
	}
	stays := e.giveBackLeases(ctx, ReleaseLeaseCommand)
	if err := e.save(); err != nil {
		return err
	}
	if len(stays) > 0 {
		return fmt.Errorf("the run %s keeps its leases in the clusters of %s: run release-lease again once they can be given back", e.Journal.ID, strings.Join(stays, "; "))
	}
	return nil
}

// giveBackLeases gives back the run's leases (command names what does it in the output) and returns the ones that
// stay: those the journal records, and those of the plan's API bindings that a command took before it could save the
// journal, if this run holds them.
func (e *Engine) giveBackLeases(ctx context.Context, command string) (stays []string) {
	j := e.Journal
	spec := e.o.Bundle.Plan.Spec
	held := slices.Clone(j.Leases)
	for _, name := range []string{spec.Target.APIBinding, spec.Source.APIBinding} {
		if name != "" && !slices.Contains(held, name) {
			// a lease taken by a command that ended before it saved the journal: given back if this run holds it
			if _, err := e.releaseLease(ctx, name); err != nil {
				fmt.Fprintf(e.o.Err, "the cluster of %s: %v\n", name, err)
			}
		}
	}
	for _, name := range held {
		released, err := e.releaseLease(ctx, name)
		switch {
		case err != nil:
			stays = append(stays, fmt.Sprintf("%s: %v", name, err))
		case !released:
			stays = append(stays, fmt.Sprintf("%s: give its keys with --bind %s=<dir>", name, name))
		default:
			j.Leases = slices.DeleteFunc(j.Leases, func(n string) bool { return n == name })
			fmt.Fprintf(e.o.Out, "%s: gave back the lease in the cluster of %s\n", command, name)
		}
	}
	return stays
}

// effects are the run's actions (<phase>.<step>, in the order they ran) whose undo a rollback would run and that it has
// not taken back: those that succeeded, failed, run or were interrupted, as the plan or the journal gives their undo.
func (e *Engine) effects() []string {
	var out []string
	for _, p := range e.Journal.Phases {
		if p.Name == "rollback" || p.Name == "retire" || p.Name == "discard" {
			continue
		}
		for _, rec := range p.Steps {
			switch rec.State {
			case Succeeded, Failed, Running, Interrupted:
				if rec.Type == "action" && undoable(e.o.Bundle, e.Journal, p.Name, rec.Name) {
					out = append(out, p.Name+"."+rec.Name)
				}
			}
		}
	}
	return out
}
