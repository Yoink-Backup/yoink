// Package switchover runs a cluster switchover outside both clusters (yoink --offline switchover, docs/switchover.md):
// a SwitchoverPlan's phases of steps, each an action in its runtime's upstream image, a procedure's action on a
// point, a data restore, a backup on request or a person's confirmation, with a journal, resume, undo and a lease.
// It knows no tool: what a step does is the action's or the procedure's, declared in their resources.
package switchover

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// Bundle is what a switchover's files declare: exactly one plan, and the actions, runtimes and binding formats its
// steps name.
type Bundle struct {
	Plan     *v1alpha2.SwitchoverPlan
	Actions  map[string]*v1alpha2.SwitchoverAction
	Runtimes map[string]*v1alpha2.ClusterBackupRuntime
	Formats  map[string]*v1alpha2.ClusterBindingFormat
	// PlanFile is the file the plan came from: a policy document the plan names by a relative path lies beside it.
	PlanFile string
	// Digest is the SHA-256 of what the run executes, which a run's journal pins: the plan, the actions its steps
	// name with their runtimes, its bindings' formats and its policy documents' content (digestOf).
	Digest string
	// policies are the plan's policy documents as Load read them: a path inside the procedure's runtime, or a
	// document's JSON (inline, or a file beside the plan read once), which the run hands to its steps.
	policies []policyDocument
	// policyErr is why a policy document could not be read, a problem of the plan.
	policyErr error
	// kinds are what the files' CustomResourceDefinitions say of their kinds' conditions, by <group>/<plural>.
	kinds map[string]kind
}

// policyDocument is one of the plan's policy documents: a path inside the procedure's runtime, or a document.
type policyDocument struct {
	Runtime  string          `json:"runtime,omitempty"`
	Document json.RawMessage `json:"document,omitempty"`
}

var documentSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// Load reads the files (YAML or JSON documents separated by ---, a rendered chart or `kubectl get -o yaml` lists
// included) and keeps the objects of the platform's group that a switchover uses; others are left out.
func Load(paths []string) (*Bundle, error) {
	b := &Bundle{
		Actions:  map[string]*v1alpha2.SwitchoverAction{},
		Runtimes: map[string]*v1alpha2.ClusterBackupRuntime{},
		Formats:  map[string]*v1alpha2.ClusterBindingFormat{},
		kinds:    map[string]kind{},
	}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for i, doc := range documentSeparator.Split(string(raw), -1) {
			if len(bytes.TrimSpace([]byte(doc))) == 0 {
				continue
			}
			data, err := yaml.YAMLToJSON([]byte(doc))
			if err != nil {
				return nil, fmt.Errorf("%s, document %d: %w", path, i+1, err)
			}
			if err := b.add(path, data); err != nil {
				return nil, fmt.Errorf("%s, document %d: %w", path, i+1, err)
			}
		}
	}
	if b.Plan == nil {
		return nil, errors.New("the files declare no SwitchoverPlan")
	}
	b.policies, b.policyErr = b.readPolicies()
	b.Digest = b.digestOf(nil)
	return b, nil
}

// readPolicies reads the plan's policy documents once: a path inside the runtime as it is, a file beside the plan
// or an inline document as its JSON.
func (b *Bundle) readPolicies() ([]policyDocument, error) {
	if b.Plan.Spec.Objects == nil {
		return nil, nil
	}
	var out []policyDocument
	for i, entry := range b.Plan.Spec.Objects.Policy {
		var path string
		if json.Unmarshal(entry.Raw, &path) == nil {
			if filepath.IsAbs(path) {
				out = append(out, policyDocument{Runtime: path})
				continue
			}
			raw, err := os.ReadFile(filepath.Join(filepath.Dir(b.PlanFile), path))
			if err != nil {
				return nil, fmt.Errorf("policy document %d: %w", i+1, err)
			}
			doc, err := yaml.YAMLToJSON(raw)
			if err != nil {
				return nil, fmt.Errorf("policy document %s: %w", path, err)
			}
			out = append(out, policyDocument{Document: doc})
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal(entry.Raw, &parsed); err != nil {
			return nil, fmt.Errorf("policy document %d is neither a path nor a document", i+1)
		}
		doc, _ := json.Marshal(parsed)
		out = append(out, policyDocument{Document: doc})
	}
	return out, nil
}

// digested is what a digest covers: the plan's steps (or its whole spec), the actions they name, the runtimes those
// run in, the binding formats they use, and the policy documents' content.
type digested struct {
	Spec     any                                          `json:"spec"`
	Actions  map[string]v1alpha2.SwitchoverActionSpec     `json:"actions"`
	Runtimes map[string]v1alpha2.BackupRuntimeSpec        `json:"runtimes"`
	Formats  map[string]v1alpha2.ClusterBindingFormatSpec `json:"formats"`
	Policies []policyDocument                             `json:"policies,omitempty"`
}

// digestOf is the SHA-256 of what a run executes: of the whole plan when steps is nil, else of those steps (a
// phase's), each with the actions the steps name (an action step's own, a removesTarget step's goneWhen), their
// runtimes (image and inline files) and binding formats, the formats of the plan bindings they bind, and the policy
// documents' content when a step is a procedure step of the plan's objects' data set, which receives them. An
// action, runtime or format no step names is not part of it.
func (b *Bundle) digestOf(steps []v1alpha2.SwitchoverPlanStep) string {
	d := digested{
		Actions:  map[string]v1alpha2.SwitchoverActionSpec{},
		Runtimes: map[string]v1alpha2.BackupRuntimeSpec{},
		Formats:  map[string]v1alpha2.ClusterBindingFormatSpec{},
	}
	spec := b.Plan.Spec
	whole := steps == nil
	if whole {
		d.Spec = spec
		for _, phase := range allPhases {
			steps = append(steps, PhaseSteps(b.Plan, phase)...)
		}
		for _, bd := range spec.Bindings {
			b.addFormat(&d, bd.FormatRef)
		}
		d.Policies = b.policies
	} else {
		d.Spec = steps
	}
	formatOf := map[string]string{}
	for _, bd := range spec.Bindings {
		formatOf[bd.Name] = bd.FormatRef
	}
	for _, s := range steps {
		for _, planName := range s.Bind {
			b.addFormat(&d, formatOf[planName])
		}
		if s.Type == "procedure" && spec.Objects != nil && s.DataSet == spec.Objects.DataSet {
			d.Policies = b.policies
		}
		if s.Type == "action" {
			b.addAction(&d, s.ActionRef)
		}
		// the check that proves the step's target gone decides the step as its own action would
		if s.GoneWhen != nil {
			b.addAction(&d, s.GoneWhen.ActionRef)
			for _, planName := range s.GoneWhen.Bind {
				b.addFormat(&d, formatOf[planName])
			}
		}
	}
	raw, _ := json.Marshal(d)
	return digest(raw)
}

// addAction adds an action, its runtime and its bindings' formats to what a digest covers.
func (b *Bundle) addAction(d *digested, name string) {
	action, ok := b.Actions[name]
	if !ok {
		return
	}
	d.Actions[action.Name] = action.Spec
	if rt, ok := b.Runtimes[action.Spec.RuntimeRef.Name]; ok {
		d.Runtimes[rt.Name] = rt.Spec
	}
	for _, bd := range action.Spec.Bindings {
		b.addFormat(d, bd.FormatRef)
	}
}

func (b *Bundle) addFormat(d *digested, name string) {
	if f, ok := b.Formats[name]; ok {
		d.Formats[name] = f.Spec
	}
}

type header struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Items      []json.RawMessage `json:"items"`
}

func (b *Bundle) add(path string, data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var h header
	if err := json.Unmarshal(data, &h); err != nil {
		return err
	}
	if h.Kind == "List" || (len(h.Items) > 0 && h.APIVersion == "v1") {
		for _, item := range h.Items {
			if err := b.add(path, item); err != nil {
				return err
			}
		}
		return nil
	}
	if h.APIVersion == "apiextensions.k8s.io/v1" && h.Kind == "CustomResourceDefinition" {
		var c crd
		if err := json.Unmarshal(data, &c); err != nil {
			return fmt.Errorf("CustomResourceDefinition: %w", err)
		}
		b.kinds[c.resource()] = c.kind()
		return nil
	}
	if h.APIVersion != api.Group+"/v1alpha2" {
		return nil
	}
	strict := func(into any) error {
		d := json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		return d.Decode(into)
	}
	switch h.Kind {
	case "SwitchoverPlan":
		if b.Plan != nil {
			return fmt.Errorf("a second SwitchoverPlan: one switchover runs one plan (the first is %s)", b.Plan.Name)
		}
		var p v1alpha2.SwitchoverPlan
		if err := strict(&p); err != nil {
			return fmt.Errorf("SwitchoverPlan: %w", err)
		}
		b.Plan, b.PlanFile = &p, path
	case "SwitchoverAction":
		var a v1alpha2.SwitchoverAction
		if err := strict(&a); err != nil {
			return fmt.Errorf("SwitchoverAction: %w", err)
		}
		b.Actions[a.Name] = &a
	case "ClusterBackupRuntime":
		var r v1alpha2.ClusterBackupRuntime
		if err := json.Unmarshal(data, &r); err != nil {
			return fmt.Errorf("ClusterBackupRuntime: %w", err)
		}
		b.Runtimes[r.Name] = &r
	case "ClusterBindingFormat":
		var f v1alpha2.ClusterBindingFormat
		if err := json.Unmarshal(data, &f); err != nil {
			return fmt.Errorf("ClusterBindingFormat: %w", err)
		}
		b.Formats[f.Name] = &f
	}
	return nil
}

// Phases are the phases a run takes, in order; retire and rollback are commands of their own.
var Phases = []string{"provision", "restore", "precheck", "freeze", "activate", "verify"}

// runPhase tells whether a phase is one a run takes, not one of the commands of their own (retire, rollback, discard).
func runPhase(phase string) bool { return slices.Contains(Phases, phase) }

// allPhases are a plan's phases in the order their steps run: provision, reset (a rerun's), the rest of those a run
// takes, then those of their own commands.
var allPhases = append(append([]string{Phases[0], "reset"}, Phases[1:]...), "retire", "rollback", "discard")

// repeatedPhases are the phases a rerun takes again after the target's provision: reset and the run's phases after
// provision.
var repeatedPhases = append([]string{"reset"}, Phases[1:]...)

// PhaseSteps returns a phase's steps by name, nil for an absent phase.
func PhaseSteps(p *v1alpha2.SwitchoverPlan, phase string) []v1alpha2.SwitchoverPlanStep {
	ph := map[string]*v1alpha2.SwitchoverPlanPhase{
		"provision": p.Spec.Phases.Provision, "reset": p.Spec.Phases.Reset, "restore": p.Spec.Phases.Restore, "precheck": p.Spec.Phases.Precheck,
		"freeze": p.Spec.Phases.Freeze, "activate": p.Spec.Phases.Activate, "verify": p.Spec.Phases.Verify,
		"retire": p.Spec.Phases.Retire, "rollback": p.Spec.Phases.Rollback, "discard": p.Spec.Phases.Discard,
	}[phase]
	if ph == nil {
		return nil
	}
	return ph.Steps
}

// PolicyMount is where a procedure step sees the work directory that PolicyArgs writes the plan's documents into.
const PolicyMount = "/work"

// PolicyArgs are the values of the parameter that receives the plan's policy documents (spec.objects.parameters.
// policy), one path per document in the plan's order, which is the order the procedure merges them in: a path inside
// the runtime as it is, and a file beside the plan (as Load read it, which the digest covers) or an inline document
// written to work/policies/<n>.json, which the step sees below PolicyMount.
func (b *Bundle) PolicyArgs(work string) ([]string, error) {
	if b.policyErr != nil {
		return nil, b.policyErr
	}
	var out []string
	for i, doc := range b.policies {
		if doc.Runtime != "" {
			out = append(out, doc.Runtime)
			continue
		}
		dir := filepath.Join(work, "policies")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%d.json", i+1)
		if err := os.WriteFile(filepath.Join(dir, name), doc.Document, 0o644); err != nil {
			return nil, err
		}
		out = append(out, PolicyMount+"/policies/"+name)
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
