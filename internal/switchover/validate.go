package switchover

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

var dataSetName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?/[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// StepRef names one step of a plan.
type StepRef struct{ Phase, Step string }

func (r StepRef) String() string { return r.Phase + "." + r.Step }

// Validate checks what the CRD's own rules cannot: that every action, runtime and binding format a step names is
// declared, that every step binds exactly what its action needs with the plan's bindings of the same format, that a
// binding a step's output provides comes from an earlier step that declares that output as a binding, that the
// parameters are the action's and of their types, and the mode's rules. It returns every problem found.
func Validate(b *Bundle) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	p := b.Plan.Spec
	switch p.Mode {
	case "fresh":
		if p.Target.Cluster == p.Source.Cluster {
			add("a fresh switchover's target is a cluster of its own: its name must differ from the source's (%s)", p.Source.Cluster)
		}
		if len(PhaseSteps(b.Plan, "freeze")) > 0 {
			add("a fresh switchover freezes nothing: remove the phase freeze")
		}
	case "adopt":
		if p.Target.Cluster != p.Source.Cluster {
			add("an adopt switchover's target takes the source's cluster name (%s), not %s", p.Source.Cluster, p.Target.Cluster)
		}
		if len(PhaseSteps(b.Plan, "reset")) > 0 {
			add("only a fresh switchover resets its target for a rerun: remove the phase reset")
		}
	default:
		add("mode %q is neither fresh nor adopt", p.Mode)
	}
	switch p.Records {
	case "", RecordsBoth:
	case RecordsTarget, RecordsSource:
		side := map[string]string{RecordsTarget: p.Target.APIBinding, RecordsSource: p.Source.APIBinding}[p.Records]
		if side == "" {
			add("records: %s writes the run's record into the %s, which has no apiBinding", p.Records, p.Records)
		}
	default:
		add("records %q is none of target, source and both", p.Records)
	}
	if b.policyErr != nil {
		add("objects: %v", b.policyErr)
	}
	if p.Objects != nil && p.Objects.DataSet == "" {
		add("objects: name the data set whose procedure restores them (objects.dataSet, <namespace>/<data set>)")
	}
	bindings := map[string]v1alpha2.SwitchoverPlanBinding{}
	for _, bd := range p.Bindings {
		bindings[bd.Name] = bd
		if _, ok := b.Formats[bd.FormatRef]; !ok {
			add("binding %s: the files declare no ClusterBindingFormat %s", bd.Name, bd.FormatRef)
		}
	}
	for _, name := range []string{p.Source.APIBinding, p.Target.APIBinding} {
		if _, ok := bindings[name]; name != "" && !ok {
			add("the plan names the API binding %s, which spec.bindings does not declare", name)
		}
	}
	if p.Data != nil {
		seen := map[string]bool{}
		for _, pair := range p.Data.Map {
			if seen[pair.From] {
				add("data: %s is mapped twice", pair.From)
			}
			seen[pair.From] = true
		}
		for _, problem := range afterProblems(p.Data.Map) {
			add("data: %s", problem)
		}
	}
	// the order steps run in, so that a binding from an output is checked to come from an earlier step
	position := map[StepRef]int{}
	n := 0
	for _, phase := range allPhases {
		for _, s := range PhaseSteps(b.Plan, phase) {
			position[StepRef{phase, s.Name}] = n
			n++
		}
	}
	provided := map[string]StepRef{}
	for _, bd := range p.Bindings {
		if bd.From == nil {
			continue
		}
		from := StepRef{bd.From.Phase, bd.From.Step}
		step, ok := findStep(b.Plan, from)
		if !ok {
			add("binding %s comes from %s, which the plan has no step for", bd.Name, from)
			continue
		}
		action := b.Actions[step.ActionRef]
		if step.Type != "action" || action == nil {
			add("binding %s comes from %s, which is no action step with a declared action", bd.Name, from)
			continue
		}
		out := slices.IndexFunc(action.Spec.Outputs, func(o v1alpha2.SwitchoverActionOutput) bool { return o.Name == bd.From.Output })
		if out < 0 || !action.Spec.Outputs[out].Binding {
			add("binding %s comes from output %s of %s, which action %s does not declare as a binding", bd.Name, bd.From.Output, from, action.Name)
			continue
		}
		provided[bd.Name] = from
	}
	selectedBefore := map[string]bool{}
	for _, phase := range allPhases {
		for _, s := range PhaseSteps(b.Plan, phase) {
			ref := StepRef{phase, s.Name}
			if s.Type == "data" && p.Data != nil {
				for _, problem := range selectionProblems(p.Data.Map, s.Select, selectedBefore) {
					add("%s: %s", ref, problem)
				}
			}
			for own, planName := range s.Bind {
				if _, ok := bindings[planName]; !ok {
					add("%s binds %s to %s, which spec.bindings does not declare", ref, own, planName)
					continue
				}
				if from, ok := provided[planName]; ok && position[from] >= position[ref] {
					add("%s uses binding %s before %s provides it", ref, planName, from)
				}
			}
			if s.RemovesTarget && phase != "discard" {
				add("%s: only a discard step removes the target", ref)
			}
			switch {
			case s.Type == "reset" && phase != "reset":
				add("%s: a reset step belongs to the phase reset", ref)
			case phase == "reset" && s.Type != "reset" && s.Type != "action" && s.Type != "confirm":
				add("%s: the phase reset takes action, confirm and reset steps, not a %s step", ref, s.Type)
			}
			if g := s.GoneWhen; g != nil {
				if !s.RemovesTarget {
					add("%s: only a step that removes the target proves it gone (goneWhen)", ref)
				}
				if b.Actions[g.ActionRef] == nil {
					add("%s: goneWhen names no SwitchoverAction %s", ref, g.ActionRef)
				}
			}
			problems = append(problems, validateStep(b, ref, s, bindings)...)
		}
	}
	return problems
}

// afterProblems are the pairs' after that name no pair of the map, the pair itself, or a cycle.
func afterProblems(pairs []v1alpha2.SwitchoverPlanDataPair) []string {
	var problems []string
	after := map[string][]string{}
	for _, pair := range pairs {
		after[pair.From] = nil
	}
	for _, pair := range pairs {
		for _, dep := range pair.After {
			_, mapped := after[dep]
			switch {
			case dep == pair.From:
				problems = append(problems, fmt.Sprintf("%s comes after itself", pair.From))
			case !mapped:
				problems = append(problems, fmt.Sprintf("%s comes after %s, which spec.data.map does not map", pair.From, dep))
			default:
				after[pair.From] = append(after[pair.From], dep)
			}
		}
	}
	// a depth-first walk: a pair met again while its own walk runs closes a cycle, reported once
	const (
		unvisited = iota
		walking
		done
	)
	mark := map[string]int{}
	var path []string
	var walk func(string) bool
	walk = func(from string) bool {
		mark[from] = walking
		path = append(path, from)
		for _, dep := range after[from] {
			switch mark[dep] {
			case walking:
				cycle := path[slices.Index(path, dep):]
				problems = append(problems, "the pairs come after each other in a cycle: "+strings.Join(cycle, ", "))
				return true
			case unvisited:
				if walk(dep) {
					return true
				}
			}
		}
		path = path[:len(path)-1]
		mark[from] = done
		return false
	}
	for _, pair := range pairs {
		if mark[pair.From] == unvisited && walk(pair.From) {
			break
		}
	}
	return problems
}

// selectionProblems are the pairs a data step selects without a pair they come after that neither the step nor an
// earlier data step selects; selectedBefore holds the pairs of the earlier data steps and takes this step's.
func selectionProblems(pairs []v1alpha2.SwitchoverPlanDataPair, selection []string, selectedBefore map[string]bool) []string {
	selected := map[string]bool{}
	for _, pair := range pairs {
		if len(selection) == 0 || slices.Contains(selection, pair.From) {
			selected[pair.From] = true
		}
	}
	var problems []string
	for _, pair := range pairs {
		if !selected[pair.From] {
			continue
		}
		for _, dep := range pair.After {
			if !selected[dep] && !selectedBefore[dep] && slices.ContainsFunc(pairs, func(p v1alpha2.SwitchoverPlanDataPair) bool { return p.From == dep }) {
				problems = append(problems, fmt.Sprintf("selects %s without %s, which it comes after and no earlier data step selects", pair.From, dep))
			}
		}
	}
	for from := range selected {
		selectedBefore[from] = true
	}
	return problems
}

func findStep(p *v1alpha2.SwitchoverPlan, ref StepRef) (v1alpha2.SwitchoverPlanStep, bool) {
	for _, s := range PhaseSteps(p, ref.Phase) {
		if s.Name == ref.Step {
			return s, true
		}
	}
	return v1alpha2.SwitchoverPlanStep{}, false
}

func validateStep(b *Bundle, ref StepRef, s v1alpha2.SwitchoverPlanStep, bindings map[string]v1alpha2.SwitchoverPlanBinding) []string {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, ref.String()+": "+fmt.Sprintf(format, args...))
	}
	switch s.Type {
	case "action":
		action, ok := b.Actions[s.ActionRef]
		if !ok {
			add("the files declare no SwitchoverAction %s", s.ActionRef)
			return problems
		}
		if _, ok := b.Runtimes[action.Spec.RuntimeRef.Name]; !ok {
			add("action %s runs in ClusterBackupRuntime %s, which the files do not declare", action.Name, action.Spec.RuntimeRef.Name)
		}
		for _, problem := range ActionProblems(action) {
			add("action %s: %s", action.Name, problem)
		}
		for _, name := range sortedKeys(s.With) {
			param, ok := action.Spec.Parameters[name]
			if !ok {
				add("action %s has no parameter %s", action.Name, name)
				continue
			}
			if !ofType(s.With[name].Raw, param.Type) {
				add("parameter %s of action %s is a %s", name, action.Name, param.Type)
				continue
			}
			if bad := notTaken(param, s.With[name].Raw); bad != "" {
				add("parameter %s of action %s takes %s, not %s", name, action.Name, enumList(param), bad)
			}
		}
		if w := action.Spec.Waits; w != nil {
			if params, err := parameters(action, s.With); err == nil {
				for _, problem := range b.waitProblems(&waitParams{w.Resource, w.Condition}, params) {
					add("%s", problem)
				}
			}
		}
		for _, name := range sortedKeys(action.Spec.Parameters) {
			if _, set := s.With[name]; !set && action.Spec.Parameters[name].Default == nil {
				add("action %s needs the parameter %s", action.Name, name)
			}
		}
		for _, name := range sortedKeys(action.Spec.Bindings) {
			planName, bound := s.Bind[name]
			if !bound {
				add("action %s needs the binding %s, which the step does not bind", action.Name, name)
				continue
			}
			if bd, ok := bindings[planName]; ok && bd.FormatRef != action.Spec.Bindings[name].FormatRef {
				add("binding %s is a %s, action %s's %s a %s", planName, bd.FormatRef, action.Name, name, action.Spec.Bindings[name].FormatRef)
			}
		}
		for _, name := range sortedKeys(s.Bind) {
			if _, ok := action.Spec.Bindings[name]; !ok {
				add("action %s has no binding %s", action.Name, name)
			}
		}
	case "procedure":
		if !dataSetName.MatchString(s.DataSet) {
			add("the data set %q is no <namespace>/<data set>", s.DataSet)
		}
		if s.Action == "" {
			add("a procedure step names the procedure's action")
		}
	case "data":
		if b.Plan.Spec.Data == nil || len(b.Plan.Spec.Data.Map) == 0 {
			add("a data step needs spec.data.map")
			break
		}
		if b.Plan.Spec.Data.Via == "workstation" {
			add("this program restores a data step's points via the cluster only (spec.data.via: cluster)")
		}
		if b.Plan.Spec.Data.Namespace == "" {
			add("a data step needs spec.data.namespace, the platform's namespace in the target")
		}
		if b.Plan.Spec.Target.APIBinding == "" {
			add("a data step needs the target's API binding (spec.target.apiBinding)")
		}
		for _, name := range []string{DataReaderBinding, DataMasterBinding} {
			if _, bound := s.Bind[name]; !bound {
				add("a data step binds %s (the source repositories' reader and the source's restore master)", name)
			}
		}
		for _, name := range sortedKeys(s.Bind) {
			if name != DataReaderBinding && name != DataMasterBinding {
				add("a data step has no binding %s", name)
			}
		}
		for _, sel := range s.Select {
			if !slices.ContainsFunc(b.Plan.Spec.Data.Map, func(p v1alpha2.SwitchoverPlanDataPair) bool { return p.From == sel }) {
				add("selects %s, which spec.data.map does not map", sel)
			}
		}
	case "reset":
		if b.Plan.Spec.Data == nil || len(b.Plan.Spec.Data.Map) == 0 {
			add("a reset step needs spec.data.map")
			break
		}
		if b.Plan.Spec.Data.Namespace == "" {
			add("a reset step needs spec.data.namespace, the platform's namespace in the target")
		}
		if b.Plan.Spec.Target.APIBinding == "" {
			add("a reset step needs the target's API binding (spec.target.apiBinding)")
		}
		if len(s.Bind) > 0 {
			add("a reset step binds nothing: it acts with the target's API binding")
		}
		for _, sel := range s.Select {
			if !slices.ContainsFunc(b.Plan.Spec.Data.Map, func(p v1alpha2.SwitchoverPlanDataPair) bool { return p.From == sel }) {
				add("selects %s, which spec.data.map does not map", sel)
			}
		}
	case "backup":
		for _, ds := range s.DataSets {
			if !dataSetName.MatchString(ds) {
				add("the data set %q is no <namespace>/<data set>", ds)
			}
		}
	case "confirm":
		if strings.TrimSpace(s.Message) == "" {
			add("a confirmation says what the person confirms")
		}
	default:
		add("type %q is none of action, procedure, data, backup, confirm and reset", s.Type)
	}
	for _, problem := range kindProblems(b, s) {
		add("%s", problem)
	}
	return problems
}

func ofType(raw []byte, typ string) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch v.(type) {
	case string:
		return typ == "string"
	case []any:
		return typ == "list"
	case bool:
		return typ == "bool"
	case float64:
		return typ == "number"
	case map[string]any:
		return typ == "object"
	}
	return false
}

// ActionProblems are what keeps an action from running whatever a step sets: a default that is none of its
// parameter's enum, a waits that names a parameter the action does not declare as a string, and an undo of a
// readOnly action.
func ActionProblems(a *v1alpha2.SwitchoverAction) []string {
	var problems []string
	if a.Spec.ReadOnly && a.Spec.Undo != nil {
		problems = append(problems, "a readOnly action has no undo")
	}
	for _, name := range sortedKeys(a.Spec.Parameters) {
		param := a.Spec.Parameters[name]
		if len(param.Enum) > 0 && param.Type != "string" && param.Type != "list" {
			problems = append(problems, fmt.Sprintf("parameter %s is a %s, which names no values it takes", name, param.Type))
			continue
		}
		if param.Default != nil {
			if bad := notTaken(param, param.Default.Raw); bad != "" {
				problems = append(problems, fmt.Sprintf("the default of parameter %s is %s, which it does not take (%s)", name, bad, enumList(param)))
			}
		}
	}
	if w := a.Spec.Waits; w != nil {
		for _, name := range []string{w.Resource, w.Condition} {
			if p, ok := a.Spec.Parameters[name]; !ok || p.Type != "string" {
				problems = append(problems, fmt.Sprintf("waits names %s, which is no string parameter of the action", name))
			}
		}
	}
	return problems
}

// notTaken is the first value of raw, a string or each item of a list, that is none of the parameter's enum; empty
// when the parameter names no values or takes them all.
func notTaken(p v1alpha2.SwitchoverActionParameter, raw []byte) string {
	if len(p.Enum) == 0 {
		return ""
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return ""
	}
	values := []any{v}
	if list, ok := v.([]any); ok {
		values = list
	}
	for _, item := range values {
		str := scalar(item)
		if !slices.ContainsFunc(p.Enum, func(e v1alpha2.StringUpTo512) bool { return string(e) == str }) {
			return str
		}
	}
	return ""
}

func enumList(p v1alpha2.SwitchoverActionParameter) string {
	values := make([]string, len(p.Enum))
	for i, e := range p.Enum {
		values[i] = string(e)
	}
	if len(values) < 2 {
		return strings.Join(values, "")
	}
	return strings.Join(values[:len(values)-1], ", ") + " or " + values[len(values)-1]
}
