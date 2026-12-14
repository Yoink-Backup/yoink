package switchover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
)

// DrillTargetName is the ConfigMap in the platform's namespace by which a cluster declares itself a drill target: the
// chart renders it with switchover.drillTarget, its key cluster naming the cluster (cluster.name). A rerun resets
// the held stores only of a cluster that declares itself the plan's target this way.
const DrillTargetName = "yoink-drill-target"

// DrillTargetChecker tells whether the cluster a target binding's keys sign in to declares itself a drill target of
// the cluster named cluster, in the platform's namespace namespace; an error says why not.
type DrillTargetChecker interface {
	DrillTarget(ctx context.Context, keys map[string]string, namespace, cluster string) error
}

// KubernetesDrillTarget reads the declaration, the ConfigMap DrillTargetName, through the cluster's API server.
type KubernetesDrillTarget struct{}

var configMaps = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// DrillTarget refuses a cluster without the ConfigMap DrillTargetName in namespace, or one whose ConfigMap names
// another cluster than cluster.
func (KubernetesDrillTarget) DrillTarget(ctx context.Context, keys map[string]string, namespace, cluster string) error {
	cfg, err := kubeapi.RESTConfig(keys)
	if err != nil {
		return err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	cm, err := client.Resource(configMaps).Namespace(namespace).Get(ctx, DrillTargetName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("the target declares itself no drill target: it has no ConfigMap %s/%s, which its platform's chart renders with switchover.drillTarget", namespace, DrillTargetName)
	}
	if err != nil {
		return fmt.Errorf("the target's drill-target declaration %s/%s: %w", namespace, DrillTargetName, err)
	}
	return drillTargetNames(cm.Object, namespace, cluster)
}

// drillTargetNames refuses a declaration whose key cluster is not cluster.
func drillTargetNames(cm map[string]any, namespace, cluster string) error {
	data, _ := cm["data"].(map[string]any)
	named, _ := data["cluster"].(string)
	if named != cluster {
		return fmt.Errorf("the ConfigMap %s/%s declares the cluster %q a drill target, not the plan's target %q", namespace, DrillTargetName, named, cluster)
	}
	return nil
}

// Rerun starts another attempt of a fresh run at the phases after provision, on the target its provision built,
// without building it again. It refuses unless the run may rerun (rerunRefusal) and the target declares itself the
// plan's drill target in a cluster other than the source's (checkDrillTarget). Once the person confirms, it closes
// the current attempt into the journal's attempts and starts the next, whose run (Run) first takes back the closed
// attempt's actions through their undo, newest first, then takes reset, whose reset steps put the held stores back,
// and the phases after it.
func (e *Engine) Rerun(ctx context.Context) error {
	return e.guarded(ctx, e.rerun)
}

func (e *Engine) rerun(ctx context.Context) error {
	j := e.Journal
	if err := rerunRefusal(e.o.Bundle, j); err != nil {
		return err
	}
	e.begin("rerun", e.stepsOf(repeatedPhases...))
	if err := e.restoreProvided(); err != nil {
		return err
	}
	if err := e.CheckDrillTarget(ctx); err != nil {
		return err
	}
	if e.o.Confirm == nil {
		return errors.New("a rerun waits for a confirmation, and no person can give one here")
	}
	spec := e.o.Bundle.Plan.Spec
	message := fmt.Sprintf("Rerun %s on its target %s: undo the actions of attempt %d after provision, reset the stores of %s that the restore hold keeps, and restore them again?",
		j.ID, spec.Target.Cluster, j.attempt(), strings.Join(resetNamespaces(e.o.Bundle), ", "))
	by, err := e.o.Confirm.Confirm(ctx, RerunConfirmation, message, nil, j.ID)
	if err != nil {
		return err
	}
	if err := e.closeAttempt(by); err != nil {
		return err
	}
	fmt.Fprintf(e.o.Out, "run %s: attempt %d on the target %s\n", j.ID, j.attempt(), spec.Target.Cluster)
	return e.run(ctx)
}

// RerunConfirmation is the confirmation point of a rerun, which --confirm gives ahead as rerun=<phrase>.
const RerunConfirmation = "rerun"

// rerunRefusal says why a run may not rerun, nil when it may: only a fresh run that provisioned its target and that
// no command ended (rolled back, retired, discarded or abandoned), never one that moved its target into service (an
// action of activate took effect), and only with a plan whose reset steps reset every pair its data steps restore,
// so that no data step writes into a store an earlier attempt filled.
func rerunRefusal(b *Bundle, j *Journal) error {
	spec := b.Plan.Spec
	switch {
	case j.Abandonment != nil:
		return j.refuseAbandoned()
	case j.Mode != "fresh" || spec.Mode != "fresh":
		return fmt.Errorf("only a fresh run reruns on its target: the target of the %s run %s is the source's successor", j.Mode, j.ID)
	case j.Retired:
		return fmt.Errorf("the run %s retired its source: its target is all there is", j.ID)
	case j.Outcome == RolledBack || len(j.Rolled) > 0:
		return fmt.Errorf("the run %s was rolled back: start a new run in a new directory", j.ID)
	case j.Outcome == Discarded || j.findPhase("discard") != nil:
		return fmt.Errorf("the run %s discards its target: start a new run in a new directory", j.ID)
	}
	if p := j.findPhase("provision"); p == nil || p.State != Succeeded {
		return fmt.Errorf("the run %s has not provisioned its target: go on with switchover run, as a rerun repeats only the phases after provision", j.ID)
	}
	if p := j.findPhase("activate"); p != nil {
		for _, rec := range p.Steps {
			if rec.Type == "action" && rec.State != Pending && rec.State != Skipped {
				return fmt.Errorf("the run %s moved its target into service (activate.%s ran): a rerun resets no cluster that took over", j.ID, rec.Name)
			}
		}
	}
	if spec.Data == nil || spec.Data.Namespace == "" {
		return errors.New("a rerun needs spec.data.namespace, the platform's namespace in the target, where the target declares itself a drill target")
	}
	if missing := unresetPairs(b); len(missing) > 0 {
		return fmt.Errorf("the plan's phase reset resets no %s, which a data step restores: add it to a reset step", strings.Join(missing, ", "))
	}
	return nil
}

// unresetPairs are the pairs of spec.data.map that a data step selects and no reset step does.
func unresetPairs(b *Bundle) []string {
	var restored, reset []string
	for _, phase := range allPhases {
		for _, s := range PhaseSteps(b.Plan, phase) {
			switch s.Type {
			case "data":
				restored = append(restored, selectedPairs(b, s)...)
			case "reset":
				reset = append(reset, selectedPairs(b, s)...)
			}
		}
	}
	var missing []string
	for _, pair := range restored {
		if !slices.Contains(reset, pair) && !slices.Contains(missing, pair) {
			missing = append(missing, pair)
		}
	}
	return missing
}

// selectedPairs are the source data sets of the pairs of spec.data.map that a data or reset step selects.
func selectedPairs(b *Bundle, s v1alpha2.SwitchoverPlanStep) []string {
	var out []string
	if b.Plan.Spec.Data == nil {
		return nil
	}
	for _, pair := range b.Plan.Spec.Data.Map {
		if len(s.Select) == 0 || slices.Contains(s.Select, pair.From) {
			out = append(out, pair.From)
		}
	}
	return out
}

// ResetPairs are the source data sets of the pairs that the current attempt's succeeded reset steps reset, as their
// records' outputs list them; none in the first attempt, which has no phase reset.
func (e *Engine) ResetPairs() []string {
	p := e.Journal.findPhase("reset")
	if p == nil || e.Journal.attempt() < 2 {
		return nil
	}
	var out []string
	for _, rec := range p.Steps {
		if rec.Type != "reset" || rec.State != Succeeded {
			continue
		}
		for from, state := range rec.Outputs {
			if state == ResetDone {
				out = append(out, from)
			}
		}
	}
	slices.Sort(out)
	return out
}

// ResetDone is the output a reset step records for each pair it reset.
const ResetDone = "Reset"

// Attempt is the number of the run's current attempt, 1 for the first: a data step of a later one replaces what the
// stores of the pairs its attempt reset hold.
func (e *Engine) Attempt() int { return e.Journal.attempt() }

// resetNamespaces are the target namespaces of the pairs the plan's reset steps select.
func resetNamespaces(b *Bundle) []string {
	var out []string
	for _, s := range PhaseSteps(b.Plan, "reset") {
		if s.Type != "reset" {
			continue
		}
		for _, pair := range b.Plan.Spec.Data.Map {
			if len(s.Select) == 0 || slices.Contains(s.Select, pair.From) {
				ns, _, _ := strings.Cut(pair.To, "/")
				if !slices.Contains(out, ns) {
					out = append(out, ns)
				}
			}
		}
	}
	return out
}

// CheckDrillTarget refuses a target whose API binding signs in to the source's API server, or which does not declare
// itself the plan's target as a drill target (Options.DrillTarget).
func (e *Engine) CheckDrillTarget(ctx context.Context) error {
	spec := e.o.Bundle.Plan.Spec
	if e.o.DrillTarget == nil {
		return errors.New("this program checks no drill target here, and a rerun resets only a declared one")
	}
	keys, err := e.Keys(spec.Target.APIBinding)
	if err != nil {
		return fmt.Errorf("the target's API binding: %w", err)
	}
	if spec.Source.APIBinding != "" {
		if source, err := e.Keys(spec.Source.APIBinding); err == nil {
			if server, same := sameServer(source, keys); same {
				return fmt.Errorf("the target's API binding signs in to the source's API server %s: a rerun resets only the target", server)
			}
		}
	}
	if err := e.o.DrillTarget.DrillTarget(ctx, keys, spec.Data.Namespace, spec.Target.Cluster); err != nil {
		return fmt.Errorf("the cluster of %s: %w", spec.Target.APIBinding, err)
	}
	return nil
}

// sameServer tells whether two Kubernetes API bindings sign in to the same API server, and names it.
func sameServer(a, b map[string]string) (string, bool) {
	ca, errA := kubeapi.RESTConfig(a)
	cb, errB := kubeapi.RESTConfig(b)
	if errA != nil || errB != nil {
		return "", false
	}
	ha, hb := strings.TrimRight(ca.Host, "/"), strings.TrimRight(cb.Host, "/")
	return ha, ha != "" && strings.EqualFold(ha, hb)
}

// stepsOf are every step of these phases.
func (e *Engine) stepsOf(phases ...string) []v1alpha2.SwitchoverPlanStep {
	var out []v1alpha2.SwitchoverPlanStep
	for _, phase := range phases {
		out = append(out, PhaseSteps(e.o.Bundle.Plan, phase)...)
	}
	for _, a := range e.Journal.Attempts {
		for _, p := range a.Phases {
			for _, rec := range p.Steps {
				if s, ok := findStep(e.o.Bundle.Plan, StepRef{p.Name, rec.Name}); ok && rec.Type == "action" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// closeAttempt moves the current attempt's phases after provision into the journal's attempts, with who confirmed the
// rerun, starts the next attempt under the plan as it is now, and moves the closed attempt's step directories below
// attempts/<attempt>/steps, where their undo finds the records they wrote.
func (e *Engine) closeAttempt(by string) error {
	j, b := e.Journal, e.o.Bundle
	now := e.o.Now().UTC()
	closed := AttemptRecord{Attempt: j.attempt(), Outcome: j.Outcome, Closed: now, Phases: []PhaseRecord{},
		Confirmation: &Confirmation{Point: RerunConfirmation, By: by, At: now, Phrase: j.ID}}
	var kept []PhaseRecord
	for _, p := range j.Phases {
		if slices.Contains(repeatedPhases, p.Name) {
			closed.Phases = append(closed.Phases, p)
		} else {
			kept = append(kept, p)
		}
	}
	j.Phases, j.Attempts, j.Attempt = kept, append(j.Attempts, closed), closed.Attempt+1
	j.Outcome, j.Ended = Running, nil
	j.Plan.Digest, j.Plan.Phases, j.Plan.Steps = b.Digest, phaseDigests(b), stepDigests(b)
	if err := e.save(); err != nil {
		return err
	}
	return moveAttemptDirs(e.o.Dir, closed.Attempt)
}

// repeatedStepDir matches the directory of a step of a phase a rerun repeats: <phase>-<nn>-<step>.
var repeatedStepDir = regexp.MustCompile(`^(` + strings.Join(repeatedPhases, "|") + `)-[0-9]{2}-`)

// moveAttemptDirs moves the step directories of the phases a rerun repeats from the run's steps directory to
// attempts/<attempt>/steps.
func moveAttemptDirs(dir string, attempt int) error {
	entries, err := os.ReadDir(filepath.Join(dir, "steps"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	to := filepath.Join(dir, "attempts", strconv.Itoa(attempt), "steps")
	for _, entry := range entries {
		if !entry.IsDir() || !repeatedStepDir.MatchString(entry.Name()) {
			continue
		}
		if err := os.MkdirAll(to, 0o700); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(dir, "steps", entry.Name()), filepath.Join(to, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

// attemptStepDir is the directory a step of a closed attempt ran in: below attempts/<attempt>/steps, else still in
// the run's steps directory (a rerun stopped before it moved it); empty when there is none.
func (e *Engine) attemptStepDir(attempt int, ref StepRef) string {
	pattern := regexp.QuoteMeta(ref.Phase) + "-[0-9][0-9]-" + regexp.QuoteMeta(ref.Step)
	for _, root := range []string{filepath.Join(e.o.Dir, "attempts", strconv.Itoa(attempt), "steps"), filepath.Join(e.o.Dir, "steps")} {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if ok, _ := regexp.MatchString("^"+pattern+"$", entry.Name()); ok && entry.IsDir() {
				return filepath.Join(root, entry.Name())
			}
		}
	}
	return ""
}

// undoEarlierAttempts takes back the actions of the closed attempts whose undo is not complete, newest attempt
// first and each attempt's actions newest first: an action that succeeded, failed, ran or was interrupted, and whose
// action as the plan now defines it has an undo, runs it in the directory it ran in and is then Undone; one without
// an undo is left as it is. A failed undo stops the run there, and the next run takes the undo up again.
func (e *Engine) undoEarlierAttempts(ctx context.Context) error {
	j := e.Journal
	for ai := len(j.Attempts) - 1; ai >= 0; ai-- {
		a := &j.Attempts[ai]
		if a.Undone {
			continue
		}
		for pi := len(a.Phases) - 1; pi >= 0; pi-- {
			p := &a.Phases[pi]
			for si := len(p.Steps) - 1; si >= 0; si-- {
				rec := &p.Steps[si]
				if err := e.undoAttemptStep(ctx, a.Attempt, StepRef{p.Name, rec.Name}, rec); err != nil {
					return err
				}
			}
		}
		a.Undone = true
		if err := e.save(); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) undoAttemptStep(ctx context.Context, attempt int, ref StepRef, rec *StepRecord) error {
	switch rec.State {
	case Succeeded, Failed, Running, Interrupted:
	default:
		return nil
	}
	if rec.Type != "action" {
		return nil
	}
	s, ok := findStep(e.o.Bundle.Plan, ref)
	action := e.o.Bundle.Actions[s.ActionRef]
	if !ok || s.Type != "action" || action == nil || action.Spec.Undo == nil {
		fmt.Fprintf(e.o.Out, "attempt %d, %s: no undo, left as it is\n", attempt, ref)
		return nil
	}
	dir := e.attemptStepDir(attempt, ref)
	if dir == "" {
		return fmt.Errorf("attempt %d, %s: its undo finds no directory the step ran in", attempt, ref)
	}
	fmt.Fprintf(e.o.Out, "attempt %d, %s: undo\n", attempt, ref)
	rec.Attempts = append(rec.Attempts, Attempt{Kind: "undo", Started: e.o.Now().UTC()})
	if err := e.save(); err != nil {
		return err
	}
	e.stepDirs[ref] = dir
	err := e.action(ctx, ref, s, rec, "undo")
	delete(e.stepDirs, ref)
	end := e.o.Now().UTC()
	rec.Attempts[len(rec.Attempts)-1].Ended = &end
	if err != nil {
		_ = e.save()
		return fmt.Errorf("attempt %d, %s: its undo: %w", attempt, ref, err)
	}
	rec.State = Undone
	return e.save()
}

// runOrder are the phases the current attempt takes, in order: those of Phases, and reset after provision in an attempt
// after the first.
func (e *Engine) runOrder() []string {
	if e.Journal.attempt() < 2 {
		return Phases
	}
	return append([]string{Phases[0], "reset"}, Phases[1:]...)
}
