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
	// Digest is the SHA-256 of the plan's canonical JSON, which a run's journal pins.
	Digest string
}

var documentSeparator = regexp.MustCompile(`(?m)^---[ \t]*$`)

// Load reads the files (YAML or JSON documents separated by ---, a rendered chart or `kubectl get -o yaml` lists
// included) and keeps the objects of the platform's group that a switchover uses; others are left out.
func Load(paths []string) (*Bundle, error) {
	b := &Bundle{
		Actions:  map[string]*v1alpha2.SwitchoverAction{},
		Runtimes: map[string]*v1alpha2.ClusterBackupRuntime{},
		Formats:  map[string]*v1alpha2.ClusterBindingFormat{},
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
	canonical, err := json.Marshal(b.Plan.Spec)
	if err != nil {
		return nil, err
	}
	b.Digest = digest(canonical)
	return b, nil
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

// PhaseSteps returns a phase's steps by name, nil for an absent phase.
func PhaseSteps(p *v1alpha2.SwitchoverPlan, phase string) []v1alpha2.SwitchoverPlanStep {
	ph := map[string]*v1alpha2.SwitchoverPlanPhase{
		"provision": p.Spec.Phases.Provision, "restore": p.Spec.Phases.Restore, "precheck": p.Spec.Phases.Precheck,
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

// PolicyArgs are the procedure's policy arguments for the plan's object restore, one --policy <path> per document in
// the plan's order, which is the order the procedure merges them in (the first matching rule decides): a path inside
// the runtime as it is, and a file beside the plan or an inline document written to work/policies/<n>.json, which the
// step sees below PolicyMount. Every document is a file, since every cluster_state.py merges its --policy files in the
// order given, and an older one merges them before any --policy-json.
func (b *Bundle) PolicyArgs(work string) ([]string, error) {
	if b.Plan.Spec.Objects == nil {
		return nil, nil
	}
	var out []string
	for i, entry := range b.Plan.Spec.Objects.Policy {
		var doc []byte
		var path string
		if json.Unmarshal(entry.Raw, &path) == nil {
			if filepath.IsAbs(path) {
				out = append(out, "--policy", path)
				continue
			}
			raw, err := os.ReadFile(filepath.Join(filepath.Dir(b.PlanFile), path))
			if err != nil {
				return nil, fmt.Errorf("policy document %d: %w", i+1, err)
			}
			if doc, err = yaml.YAMLToJSON(raw); err != nil {
				return nil, fmt.Errorf("policy document %s: %w", path, err)
			}
		} else {
			var parsed map[string]any
			if err := json.Unmarshal(entry.Raw, &parsed); err != nil {
				return nil, fmt.Errorf("policy document %d is neither a path nor a document", i+1)
			}
			doc, _ = json.Marshal(parsed)
		}
		dir := filepath.Join(work, "policies")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		name := fmt.Sprintf("%d.json", i+1)
		if err := os.WriteFile(filepath.Join(dir, name), doc, 0o644); err != nil {
			return nil, err
		}
		out = append(out, "--policy", PolicyMount+"/policies/"+name)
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
