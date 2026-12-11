package switchover

import (
	"fmt"
	"io"
	"strings"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// PlanReport is the review document of a switchover (`switchover plan`): what it will do, step by step, what it needs
// and where it stops for a person. It changes nothing.
type PlanReport struct {
	Plan          string          `json:"plan"`
	Digest        string          `json:"digest"`
	Mode          string          `json:"mode"`
	Source        string          `json:"source"`
	Target        string          `json:"target"`
	Repositories  []string        `json:"repositories"`
	Bindings      []BindingReport `json:"bindings"`
	Objects       string          `json:"objects,omitempty"`
	Policy        []string        `json:"policy,omitempty"`
	Unmatched     string          `json:"unmatched,omitempty"`
	Data          []string        `json:"data,omitempty"`
	Phases        []PhaseReport   `json:"phases"`
	Confirmations []string        `json:"confirmations"`
	WithoutUndo   []string        `json:"withoutUndo"`
	ToBind        []string        `json:"toBind"`
	Problems      []string        `json:"problems"`
	// Classification is the object restore's dry run, when a point was given (the procedure's classify).
	Classification map[string]any `json:"classification,omitempty"`
}

// BindingReport is one binding of the plan and where its value comes from.
type BindingReport struct {
	Name   string `json:"name"`
	Format string `json:"format"`
	From   string `json:"from"`
}

// PhaseReport is one phase's steps.
type PhaseReport struct {
	Name  string       `json:"name"`
	Steps []StepReport `json:"steps"`
}

// StepReport is one step: what runs and how.
type StepReport struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Runs    string `json:"runs"`
	Undo    string `json:"undo"`
	Confirm string `json:"confirm,omitempty"`
	// Kind is check or change (StepKind): a run with --keep-going goes on past a failed check.
	Kind string `json:"kind"`
	// Optional are the step's optional bindings (an action binding's optional) whose plan binding comes from a step's
	// output: each runs absent when that step has not succeeded in the run.
	Optional []string `json:"optional,omitempty"`
}

// BuiltInConfirmations are the confirmations every run makes whatever its plan says.
var BuiltInConfirmations = []string{
	"before the first step of freeze (the first write to the source)",
	"before retire and discard",
}

// Report describes the plan.
func Report(b *Bundle) PlanReport {
	p := b.Plan.Spec
	r := PlanReport{
		Plan: b.Plan.Name, Digest: b.Digest, Mode: p.Mode, Source: p.Source.Cluster, Target: p.Target.Cluster,
		Problems: Validate(b), Confirmations: []string{}, WithoutUndo: []string{}, ToBind: []string{},
	}
	for _, repo := range p.Repositories {
		line := fmt.Sprintf("%s: %s", repo.Site, repo.Bucket)
		if repo.ObjectBucket != "" {
			line += ", objects " + repo.ObjectBucket
		}
		if repo.Endpoint != "" {
			line += " at " + repo.Endpoint
		}
		r.Repositories = append(r.Repositories, line)
	}
	for _, bd := range p.Bindings {
		from := "--bind"
		if bd.From != nil {
			from = fmt.Sprintf("output %s of %s.%s", bd.From.Output, bd.From.Phase, bd.From.Step)
		} else {
			r.ToBind = append(r.ToBind, bd.Name)
		}
		if bd.Required != nil && !*bd.Required {
			from += " (optional)"
		}
		r.Bindings = append(r.Bindings, BindingReport{bd.Name, bd.FormatRef, from})
	}
	if p.Objects != nil {
		for _, entry := range p.Objects.Policy {
			r.Policy = append(r.Policy, strings.Trim(string(entry.Raw), `"`))
		}
		r.Unmatched = p.Objects.Unmatched
		r.Objects = p.Objects.DataSet
	}
	if p.Data != nil {
		point := "latest"
		if p.Data.Defaults != nil && p.Data.Defaults.Point != "" {
			point = p.Data.Defaults.Point
		}
		for _, pair := range p.Data.Map {
			line := fmt.Sprintf("%s -> %s (point %s, via %s", pair.From, pair.To, point, orDefault(p.Data.Via, "cluster"))
			if len(pair.After) > 0 {
				line += ", after " + strings.Join(pair.After, ", ")
			}
			r.Data = append(r.Data, line+")")
		}
	}
	for _, phase := range allPhases {
		steps := PhaseSteps(b.Plan, phase)
		if len(steps) == 0 {
			continue
		}
		pr := PhaseReport{Name: phase}
		for _, s := range steps {
			ref := StepRef{phase, s.Name}
			sr := StepReport{Name: s.Name, Type: s.Type, Runs: runs(b, s), Undo: undo(b, s), Confirm: s.Confirm, Kind: StepKind(b, s), Optional: optionalBindings(b, s)}
			if sr.Undo == "none" {
				r.WithoutUndo = append(r.WithoutUndo, ref.String())
			}
			if s.Type == "confirm" {
				r.Confirmations = append(r.Confirmations, fmt.Sprintf("%s: %s", ref, strings.TrimSpace(s.Message)))
			} else if s.Confirm != "" {
				r.Confirmations = append(r.Confirmations, fmt.Sprintf("%s: %s the step", ref, s.Confirm))
			}
			pr.Steps = append(pr.Steps, sr)
		}
		r.Phases = append(r.Phases, pr)
	}
	r.Confirmations = append(r.Confirmations, BuiltInConfirmations...)
	return r
}

// optionalBindings are an action step's optional bindings whose plan binding comes from a step's output, each with
// when the step runs without it.
func optionalBindings(b *Bundle, s v1alpha2.SwitchoverPlanStep) []string {
	action := b.Actions[s.ActionRef]
	if s.Type != "action" || action == nil {
		return nil
	}
	var out []string
	for _, own := range sortedKeys(action.Spec.Bindings) {
		if !action.Spec.Bindings[own].Optional {
			continue
		}
		for _, bd := range b.Plan.Spec.Bindings {
			if bd.Name == s.Bind[own] && bd.From != nil {
				out = append(out, fmt.Sprintf("%s (%s): absent when %s.%s has not succeeded", own, bd.Name, bd.From.Phase, bd.From.Step))
			}
		}
	}
	return out
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

func runs(b *Bundle, s v1alpha2.SwitchoverPlanStep) string {
	switch s.Type {
	case "action":
		out := "action " + s.ActionRef
		if s.Where != "" && s.Where != "workstation" {
			out += fmt.Sprintf(" in the %s cluster (namespace %s)", s.Where, s.Namespace)
		}
		if s.Network != "" && s.Network != "none" {
			out += ", network " + s.Network
		}
		return out
	case "procedure":
		out := fmt.Sprintf("%s of %s, point %s", s.Action, s.DataSet, orDefault(s.Point, "latest"))
		for _, name := range sortedKeys(s.Set) {
			args := make([]string, len(s.Set[name]))
			for i, a := range s.Set[name] {
				args[i] = string(a)
			}
			out += fmt.Sprintf(", %s=%s", name, strings.Join(args, " "))
		}
		return out
	case "data":
		if len(s.Select) == 0 {
			return "restore every pair of spec.data.map"
		}
		return "restore " + strings.Join(s.Select, ", ")
	case "reset":
		if len(s.Select) == 0 {
			return "reset the target store of every pair of spec.data.map"
		}
		return "reset the target stores of " + strings.Join(s.Select, ", ")
	case "backup":
		kind := "backups on request"
		if s.Final {
			kind = "final backups"
		}
		return kind + " of " + strings.Join(s.DataSets, ", ")
	case "confirm":
		return "a person confirms"
	}
	return s.Type
}

func undo(b *Bundle, s v1alpha2.SwitchoverPlanStep) string {
	switch s.Type {
	case "action":
		if a := b.Actions[s.ActionRef]; a != nil && a.Spec.Undo != nil {
			return "the action's undo"
		}
		return "none"
	case "procedure":
		if s.Action == "freeze" {
			return "release from the objects' record"
		}
		return "none"
	case "confirm":
		return "-"
	}
	return "none"
}

// WriteText writes the report for a person to read.
func (r PlanReport) WriteText(w io.Writer) {
	fmt.Fprintf(w, "SwitchoverPlan %s (%s): %s -> %s\n", r.Plan, r.Mode, r.Source, r.Target)
	fmt.Fprintf(w, "digest %s\n\n", r.Digest)
	fmt.Fprintln(w, "repositories:")
	for _, line := range r.Repositories {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintln(w, "\nbindings:")
	for _, bd := range r.Bindings {
		fmt.Fprintf(w, "  %-20s %-24s %s\n", bd.Name, bd.Format, bd.From)
	}
	if r.Objects != "" {
		fmt.Fprintf(w, "\nobjects: %s (unmatched: %s)\n", r.Objects, orDefault(r.Unmatched, "fail"))
	}
	if len(r.Policy) > 0 {
		fmt.Fprintln(w, "object policy:")
		for _, line := range r.Policy {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	if len(r.Data) > 0 {
		fmt.Fprintln(w, "\ndata:")
		for _, line := range r.Data {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	for _, ph := range r.Phases {
		fmt.Fprintf(w, "\n%s:\n", ph.Name)
		for i, s := range ph.Steps {
			more := ""
			if s.Kind == KindCheck {
				more = ", a check"
			}
			if s.Confirm != "" {
				more += ", confirmed " + s.Confirm
			}
			fmt.Fprintf(w, "  %d. %-28s %s (undo: %s%s)\n", i+1, s.Name, s.Runs, s.Undo, more)
			for _, line := range s.Optional {
				fmt.Fprintf(w, "     optional binding %s\n", line)
			}
		}
	}
	list := func(title string, lines []string) {
		fmt.Fprintf(w, "\n%s:\n", title)
		if len(lines) == 0 {
			fmt.Fprintln(w, "  none")
		}
		for _, line := range lines {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	list("confirmations", r.Confirmations)
	list("steps without an undo", r.WithoutUndo)
	list("bindings to give with --bind", r.ToBind)
	if r.Classification != nil {
		fmt.Fprintln(w, "\nobject classes (classify):")
		writeClassification(w, r.Classification)
	}
	list("problems", r.Problems)
}

func writeClassification(w io.Writer, c map[string]any) {
	if classes, ok := c["classes"].(map[string]any); ok {
		for _, name := range sortedKeys(classes) {
			counts, _ := classes[name].(map[string]any)
			total := 0.0
			for _, v := range counts {
				f, _ := v.(float64)
				total += f
			}
			fmt.Fprintf(w, "  %-10s %4.0f", name, total)
			for _, res := range sortedKeys(counts) {
				fmt.Fprintf(w, "  %s=%v", res, counts[res])
			}
			fmt.Fprintln(w)
		}
	}
	if unmatched, ok := c["unmatched"].([]any); ok {
		fmt.Fprintf(w, "  unmatched  %4d\n", len(unmatched))
		for _, u := range unmatched {
			fmt.Fprintf(w, "    %v\n", u)
		}
	}
	if changes, ok := c["transformed"].(map[string]any); ok && len(changes) > 0 {
		fmt.Fprintln(w, "  transformed:")
		for _, ref := range sortedKeys(changes) {
			fmt.Fprintf(w, "    %s: %v\n", ref, changes[ref])
		}
	}
}

// ClassificationProblems are the problems the object restore's dry run (the procedure's classify) shows for a plan
// whose objects take the policy unmatched: under fail (the default) every object no class takes, which would stop the
// restore before it writes anything; under every policy each object whose transform failed.
func ClassificationProblems(unmatched string, c map[string]any) []string {
	var problems []string
	if objects, ok := c["unmatched"].([]any); ok && len(objects) > 0 && orDefault(unmatched, "fail") == "fail" {
		refs := make([]string, len(objects))
		for i, o := range objects {
			refs[i] = fmt.Sprint(o)
		}
		problems = append(problems, fmt.Sprintf("objects: %d objects of the point no class takes (unmatched: fail): %s",
			len(objects), strings.Join(refs, ", ")))
	}
	if failed, ok := c["failed"].(map[string]any); ok {
		for _, ref := range sortedKeys(failed) {
			problems = append(problems, fmt.Sprintf("objects: %s: %v", ref, failed[ref]))
		}
	}
	return problems
}
