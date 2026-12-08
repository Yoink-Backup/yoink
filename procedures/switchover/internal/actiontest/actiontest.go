// Package actiontest loads the switchover actions of a recipe of the chart (deploy/charts/yoink/recipes) and runs
// them in their runtimes' upstream images, for the directory's tests: the runtime's inline files mounted read-only at
// its mount path, each binding's files at /bindings/<name>, a writable /work, the arguments expanded from the
// action's parameters as a procedure step's are, and the container under the platform's security context
// (containertest). Loading checks every object against its generated CRD (schema and rules) and decodes it strictly
// into the API's types; Validate checks what the switchover checks of an action before it runs one: its runtime is
// declared beside it, its arguments name only declared parameters, its defaults are values it takes and its waits
// names its parameters.
package actiontest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/switchover"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// Group is the API group and version of the switchover's resources.
const Group = "backup.yoink-backup.org/v1alpha2"

// ActionSpec is a SwitchoverAction's spec, ParameterSpec one of its parameters.
type (
	ActionSpec    = v1alpha2.SwitchoverActionSpec
	ParameterSpec = v1alpha2.SwitchoverActionParameter
	// RuntimeSpec is a ClusterBackupRuntime's spec.
	RuntimeSpec = v1alpha2.BackupRuntimeSpec
)

// Ref is a runtime image's first registry and its digest.
func Ref(r RuntimeSpec) string { return r.Image.Sources[0].Registry + "@" + r.Image.Digest }

// Set is the actions, runtimes and binding formats of one recipe.
type Set struct {
	Actions  map[string]ActionSpec
	Runtimes map[string]RuntimeSpec
	Formats  []string
}

type header struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
}

// Load reads the chart's recipe name as the chart renders it: each SwitchoverAction and ClusterBackupRuntime decoded
// strictly into the API's types and valid under its generated CRD's schema and rules, as the API server would admit it.
func Load(t *testing.T, name string) *Set {
	t.Helper()
	path := recipe.Manifests(t, t.TempDir(), name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := &Set{Actions: map[string]ActionSpec{}, Runtimes: map[string]RuntimeSpec{}}
	for _, part := range strings.Split(string(raw), "\n---\n") {
		// the separator's newline ends the document before it
		data, err := yaml.YAMLToJSON([]byte(part + "\n"))
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		var h header
		if err := json.Unmarshal(data, &h); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if h.Kind == "" {
			continue
		}
		if h.APIVersion != Group {
			t.Fatalf("%s: %s %s is not of %s", path, h.Kind, h.Metadata.Name, Group)
		}
		recipe.Admitted(t, h.Kind, data)
		switch h.Kind {
		case "SwitchoverAction":
			var a v1alpha2.SwitchoverAction
			strict(t, data, &a)
			s.Actions[a.Name] = a.Spec
		case "ClusterBackupRuntime":
			var r v1alpha2.ClusterBackupRuntime
			strict(t, data, &r)
			s.Runtimes[r.Name] = r.Spec
		case "ClusterBindingFormat":
			s.Formats = append(s.Formats, h.Metadata.Name)
		default:
			t.Fatalf("%s: unexpected kind %s", path, h.Kind)
		}
	}
	return s
}

func strict(t *testing.T, data []byte, into any) {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		t.Fatalf("%s: %v", data[:min(len(data), 200)], err)
	}
}

var reference = regexp.MustCompile(`\$\(parameters\.([A-Za-z0-9_]+)(\[\*\])?\)`)

// Expand is a command's argument vector with the parameters' values: an entire $(parameters.name[*]) argument becomes
// the list's items, and $(parameters.name) inside an argument the string's value. with gives values by name; the
// others take their defaults.
func Expand(exec []v1alpha2.StringUpTo8192, params map[string]ParameterSpec, with map[string]any) ([]string, error) {
	values := map[string]any{}
	for name, p := range params {
		if v, ok := with[name]; ok {
			values[name] = v
			continue
		}
		if p.Default == nil {
			continue
		}
		var v any
		if err := json.Unmarshal(p.Default.Raw, &v); err != nil {
			return nil, fmt.Errorf("parameter %s: default: %w", name, err)
		}
		values[name] = v
	}
	for name := range with {
		if _, ok := params[name]; !ok {
			return nil, fmt.Errorf("no parameter %s is declared", name)
		}
	}
	var out []string
	for _, a := range exec {
		arg := string(a)
		if m := reference.FindStringSubmatch(arg); m != nil && m[0] == arg && m[2] != "" {
			items, err := list(values, params, m[1])
			if err != nil {
				return nil, err
			}
			out = append(out, items...)
			continue
		}
		var failed error
		expanded := reference.ReplaceAllStringFunc(arg, func(ref string) string {
			m := reference.FindStringSubmatch(ref)
			if m[2] != "" {
				failed = fmt.Errorf("%s expands a list, so it must be an entire argument", ref)
				return ""
			}
			p, ok := params[m[1]]
			if !ok || p.Type != "string" {
				failed = fmt.Errorf("%s names no declared string parameter", ref)
				return ""
			}
			v, ok := values[m[1]].(string)
			if !ok {
				failed = fmt.Errorf("parameter %s is not given and has no string default", m[1])
			}
			return v
		})
		if failed != nil {
			return nil, failed
		}
		out = append(out, expanded)
	}
	return out, nil
}

func list(values map[string]any, params map[string]ParameterSpec, name string) ([]string, error) {
	if p, ok := params[name]; !ok || p.Type != "list" {
		return nil, fmt.Errorf("$(parameters.%s[*]) names no declared list parameter", name)
	}
	raw, ok := values[name].([]any)
	if !ok {
		if s, isStrings := values[name].([]string); isStrings {
			return s, nil
		}
		return nil, fmt.Errorf("parameter %s is not given and has no list default", name)
	}
	var items []string
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("parameter %s holds %v, which is not a string", name, v)
		}
		items = append(items, s)
	}
	return items, nil
}

// Validate checks what the CRD's schema cannot of every action of the set: a description, a runtime declared in the
// same recipe, commands that name only declared parameters (of the types string and list, which an argument takes),
// bindings of known formats and an output of the summary.
func (s *Set) Validate(t *testing.T, formats ...string) {
	t.Helper()
	known := append(slices.Clone(s.Formats), formats...)
	if len(s.Actions) == 0 {
		t.Fatal("the recipe declares no SwitchoverAction")
	}
	for name, a := range s.Actions {
		if a.Description == "" {
			t.Errorf("%s has no description", name)
		}
		if _, ok := s.Runtimes[a.RuntimeRef.Name]; !ok || a.RuntimeRef.Kind != "ClusterBackupRuntime" {
			t.Errorf("%s names the runtime %s %s, which the recipe does not declare", name, a.RuntimeRef.Kind, a.RuntimeRef.Name)
		}
		if len(a.Run.Exec) == 0 {
			t.Errorf("%s has no run command", name)
		}
		// every parameter given as a placeholder: what is left unexpanded is a reference to an undeclared one
		with := map[string]any{}
		for p, decl := range a.Parameters {
			with[p] = map[string]any{"string": "x", "list": []any{"x"}}[decl.Type]
		}
		for _, c := range []*v1alpha2.SwitchoverActionCommand{&a.Run, a.Check, a.Undo} {
			if c == nil {
				continue
			}
			if _, err := Expand(c.Exec, a.Parameters, with); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if _, err := Expand(c.Exec, a.Parameters, nil); err != nil && !strings.Contains(err.Error(), "not given") {
				t.Errorf("%s: defaults: %v", name, err)
			}
		}
		for b, decl := range a.Bindings {
			if !slices.Contains(known, decl.FormatRef) {
				t.Errorf("%s: binding %s has the unknown format %s", name, b, decl.FormatRef)
			}
		}
		for _, problem := range switchover.ActionProblems(&v1alpha2.SwitchoverAction{Spec: a}) {
			t.Errorf("%s: %s", name, problem)
		}
		if !slices.ContainsFunc(a.Outputs, func(o v1alpha2.SwitchoverActionOutput) bool { return o.Path == "/work/out/summary.json" }) {
			t.Errorf("%s declares no output of its summary, /work/out/summary.json", name)
		}
	}
}

// Embedded fails unless the runtime's inline files are exactly the given source files, by name.
func (s *Set) Embedded(t *testing.T, runtime string, sources ...string) {
	t.Helper()
	r, ok := s.Runtimes[runtime]
	if !ok || r.Files == nil {
		t.Fatalf("no runtime %s with files", runtime)
	}
	want := map[string]bool{}
	for _, path := range sources {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		want[name] = true
		if string(r.Files.Items[name]) != string(data) {
			t.Errorf("the recipe embeds another %s: copy %s into the runtime %s's files", name, path, runtime)
		}
	}
	for name := range r.Files.Items {
		if !want[name] {
			t.Errorf("the runtime %s's file %s has no source", runtime, name)
		}
	}
}

// Result is what one command of an action did.
type Result struct {
	Code           int
	Stdout, Stderr string
	// Summary is /work/out/summary.json as the command left it, nil when it left none.
	Summary map[string]any
}

// Runner runs a set's actions in their images on one engine network.
type Runner struct {
	P       *containertest.Platform
	Set     *Set
	Network string
	// Work is the directory mounted at /work: one run's record stays there for its undo.
	Work string
}

// NewRunner is a runner with a fresh work directory.
func NewRunner(t *testing.T, p *containertest.Platform, s *Set, network string) *Runner {
	t.Helper()
	return &Runner{P: p, Set: s, Network: network, Work: t.TempDir()}
}

// Do runs one command (run, check or undo) of an action with these parameters and bindings (name to directory).
func (r *Runner) Do(t *testing.T, action, command string, with map[string]any, bindings map[string]string) Result {
	t.Helper()
	a, ok := r.Set.Actions[action]
	if !ok {
		t.Fatalf("no action %s", action)
	}
	c := map[string]*v1alpha2.SwitchoverActionCommand{"run": &a.Run, "check": a.Check, "undo": a.Undo}[command]
	if c == nil {
		t.Fatalf("%s has no %s command", action, command)
	}
	argv, err := Expand(c.Exec, a.Parameters, with)
	if err != nil {
		t.Fatalf("%s %s: %v", action, command, err)
	}
	rt := r.Set.Runtimes[a.RuntimeRef.Name]
	var mounts []replay.Mount
	if rt.Files != nil {
		files := t.TempDir()
		for name, content := range rt.Files.Items {
			if err := os.WriteFile(filepath.Join(files, name), []byte(string(content)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		mounts = append(mounts, replay.Mount{Source: files, Target: rt.Files.MountPath, ReadOnly: true})
	}
	for name, decl := range a.Bindings {
		dir, ok := bindings[name]
		if !ok {
			t.Fatalf("%s needs the binding %s of the format %s", action, name, decl.FormatRef)
		}
		mounts = append(mounts, replay.Mount{Source: dir, Target: "/bindings/" + name, ReadOnly: true})
	}
	for name := range bindings {
		if _, ok := a.Bindings[name]; !ok {
			t.Fatalf("%s declares no binding %s", action, name)
		}
	}
	if err := os.RemoveAll(filepath.Join(r.Work, "out")); err != nil {
		t.Fatal(err)
	}
	mounts = append(mounts, replay.Mount{Source: r.Work, Target: "/work"})
	user := int64(0)
	if rt.User != nil {
		user = *rt.User
	}
	container := replay.Container{
		Name:  "yoink-action-" + strings.ToLower(strings.ReplaceAll(action, "_", "-")) + "-" + randomSuffix(),
		Image: Ref(rt), Network: r.Network, Entrypoint: argv[0], Args: argv[1:], Mounts: mounts, Tmpfs: []string{"/tmp"},
		Security: coordinator.ContainerSecurity(user, nil),
	}
	var stdout, stderr strings.Builder
	code, err := r.P.Engine.Run(context.Background(), container, nil, &stdout, &stderr)
	if err != nil {
		t.Fatalf("%s %s: %v", action, command, err)
	}
	res := Result{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
	if data, err := os.ReadFile(filepath.Join(r.Work, "out", "summary.json")); err == nil {
		if err := json.Unmarshal(data, &res.Summary); err != nil {
			t.Fatalf("%s %s wrote a summary that is not JSON: %v", action, command, err)
		}
	}
	t.Logf("%s %s exited %d\nstdout: %s\nstderr: %s", action, command, code, res.Stdout, res.Stderr)
	return res
}

// Must is Do that fails the test unless the command exits with the wanted code.
func (r *Runner) Must(t *testing.T, code int, action, command string, with map[string]any, bindings map[string]string) Result {
	t.Helper()
	res := r.Do(t, action, command, with, bindings)
	if res.Code != code {
		t.Fatalf("%s %s exited %d, want %d:\n%s\n%s", action, command, res.Code, code, res.Stdout, res.Stderr)
	}
	return res
}

// Images skips the test unless YOINK_PROCEDURE_IMAGES=1, the pipeline's procedures job.
func Images(t *testing.T) {
	t.Helper()
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the actions in their images")
	}
}
