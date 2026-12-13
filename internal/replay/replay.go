// Package replay runs a procedure point's frozen restore and verify steps on a workstation, with nothing but the point an
// offline restore wrote, a container engine (podman or docker) and the procedure's own upstream images: each step in
// its own container of its runtime's image, through the program's procedure-step as a step's Job runs it, sharing the
// point's files and a work directory as in the cluster; the target profile's recovery services started from their
// frozen runtimes on a network without a way out, or an existing endpoint the person names. It knows no target: every
// command, image and binding comes from the point's catalog and the declarations the person names.
package replay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/dirtar"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

// Options are a replay's inputs.
type Options struct {
	// Point is the tar an offline restore wrote (<cluster>-<namespace>-<data set>-<run>.tar), Manifest the copy of its
	// manifest beside it.
	Point, Manifest string
	// Parent is an existing private directory on an encrypted disk: the replay works in a new directory of it.
	Parent string
	// Current are the declarations as they are now (procedures, runtimes, binding formats, recovery services), which
	// replace what the point froze where they declare it replaced, and supply what the point did not freeze.
	Current *Declarations
	// Bundles are the retained recovery bundle's OCI layouts, in the order to try, before any registry.
	Bundles []string
	// Worker is the Linux program the steps run (procedure-step), mounted read-only at /tools/yoink.
	Worker string
	// Bindings are the keys of bindings the person supplies: a target profile's connection bindings when the target is
	// an existing endpoint, and the prepare steps' bindings. Values are a target profile's scalar bindings of an
	// existing endpoint.
	Bindings map[string]map[string]string
	// Refresh keeps the keys of a binding of Bindings current whose keys change while a step runs (a token that
	// expires): it runs beside each step's container that mounts the binding, calling write with the new keys, until
	// its context ends. The binding's environment variables keep the keys the step started with.
	Refresh map[string]func(ctx context.Context, write func(keys map[string]string) error)
	Values  map[string]string
	// ConfigMaps and Secrets are directories whose files are the keys of a ConfigMap or Secret a recovery service
	// mounts, by name.
	ConfigMaps, Secrets map[string]string
	// Network is the engine network the steps join when the target is an existing endpoint; empty for the engine's
	// default.
	Network string
	// StepTimeout bounds each step; ReadyTimeout caps a service's declared readiness timeout, when shorter.
	StepTimeout time.Duration
	// Action is what the replay runs: empty for the restore steps and then the verify steps, restore or verify for
	// that phase alone, else the procedure's extra action of that name (spec.actions.extra.<name>). An extra action whose
	// steps bind no target binding runs without a target.
	Action string
	// Set replaces declared parameters' values for this run, each a list of strings as the procedure declares
	// parameters; an undeclared parameter is refused. The report records them.
	Set map[string][]string
	// Keep keeps the target running and the run's files after the replay, for a person to inspect or use them.
	Keep bool
	// Work is an existing directory the steps use as /work instead of the replay's own, kept after the replay: the
	// procedure steps of a switchover on one point share it, so a verify finds its restore's report.
	Work   string
	Engine Engine
	// Out receives progress, Err the steps' standard error.
	Out, Err io.Writer
}

// Report is a replay's record, like a Restore's status: the point, the procedure that ran, the target, each step with
// its exit code and outputs, and the outcome.
type Report struct {
	Version   int                `json:"version"`
	DataSet   string             `json:"dataSet"`
	Run       string             `json:"run"`
	Procedure string             `json:"procedure"`
	Replaced  *api.StepProcedure `json:"replaced,omitempty"`
	// Action is the extra action or the phase the person named (--action); empty for a restore with its verify.
	Action string `json:"action,omitempty"`
	// Set are the parameters the person replaced for this run (--set), with their values.
	Set map[string][]string `json:"set,omitempty"`
	// Target is services (the profile's recovery services, started here), existing (an endpoint the person named)
	// or none (steps that work on the point alone).
	Target   string          `json:"target"`
	Services []ServiceReport `json:"services,omitempty"`
	Steps    []StepReport    `json:"steps"`
	Outcome  string          `json:"outcome"`
	Message  string          `json:"message,omitempty"`
	Started  time.Time       `json:"started"`
	Finished time.Time       `json:"finished"`
	// Directory is where the replay worked; Kept tells whether its files and target are still there.
	Directory string `json:"directory"`
	Kept      bool   `json:"kept"`
}

// ServiceReport is one recovery service the replay started.
type ServiceReport struct {
	Name      string `json:"name"`
	Image     string `json:"image"`
	Container string `json:"container"`
	State     string `json:"state"`
	Message   string `json:"message,omitempty"`
}

// StepReport is one step: as a Restore records it (api.Step), with its exit code, digest, image, outputs and the file
// its standard error went to.
type StepReport struct {
	api.Step
	Phase    string            `json:"phase"`
	Index    int               `json:"index"`
	Digest   string            `json:"digest"`
	Image    string            `json:"image"`
	ExitCode *int              `json:"exitCode,omitempty"`
	Outputs  map[string]string `json:"outputs,omitempty"`
	Log      string            `json:"log,omitempty"`
}

// Outcomes of a replay. RestoredNothing is a replay that succeeded without restoring an object of its point: its
// procedure's restoredCount output (spec.restoredCount) reported "0".
const (
	Succeeded       = "Succeeded"
	Failed          = "Failed"
	RestoredNothing = api.RestoredNothing
)

// Passed reports whether a replay's outcome is a success: Succeeded, or RestoredNothing.
func Passed(outcome string) bool { return outcome == Succeeded || outcome == RestoredNothing }

// procedureSpec is what a replay reads of a frozen procedure.
type procedureSpec struct {
	Artifacts map[string]struct {
		Path string `json:"path"`
	} `json:"artifacts"`
	PrepareBindings map[string]struct {
		ConfigRef string `json:"configRef"`
	} `json:"prepareBindings"`
	CaptureBindings map[string]struct {
		ConfigRef string `json:"configRef"`
	} `json:"captureBindings"`
	Actions api.Actions[struct {
		Bind  string `json:"bind"`
		Stdin *struct {
			Artifact string `json:"artifact"`
		} `json:"stdin"`
		Outputs map[string]struct {
			Type string `json:"type"`
		} `json:"outputs"`
	}] `json:"actions"`
}

// profileSpec is what a replay reads of a frozen target profile.
type profileSpec struct {
	Services map[string]struct {
		ImageRef string `json:"imageRef"`
		Kind     string `json:"kind"`
	} `json:"services"`
	Bindings map[string]struct {
		From      string `json:"from"`
		ConfigRef string `json:"configRef"`
	} `json:"bindings"`
}

// run is one replay in progress.
type run struct {
	o   Options
	dir string
	// work is the steps' /work: Options.Work, or the replay's own
	work     string
	report   *Report
	catalog  []byte
	c        enrollment.CaptureCatalog
	proc     procedureSpec
	profile  profileSpec
	evidence []procedure.Input
	outputs  map[string]string
	// point is where the point's files lie in its tar, which the steps read their artifacts from; nil for a capture
	point *loadedPoint
	// replacements are the current runtimes that replace frozen ones; runtimes every declaration a step may run.
	replacements map[procedure.ReplacementKey]procedure.Replacement
	runtimes     []*unstructured.Unstructured
	images       map[string]string
	network      string
	containers   []string
	seq          int
}

// Replay runs a point's restore and verify steps and returns its report, which it also writes to report.json in its
// directory. The error is the replay's own failure (an unreadable point, no engine); a step that fails is the report's
// outcome, with the error that says which.
func Replay(ctx context.Context, o Options) (*Report, error) {
	if o.Engine == nil || o.Worker == "" || o.Point == "" || o.Parent == "" {
		return nil, errors.New("a replay needs a point, a private parent directory, a container engine and the step program")
	}
	if o.StepTimeout <= 0 {
		o.StepTimeout = time.Hour
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Err == nil {
		o.Err = io.Discard
	}
	if o.Current == nil {
		o.Current = &Declarations{}
	}
	if o.Manifest == "" {
		o.Manifest = strings.TrimSuffix(o.Point, ".tar") + ".manifest.json"
	}
	dir, err := os.MkdirTemp(o.Parent, "yoink-replay-")
	if err != nil {
		return nil, err
	}
	r := &run{o: o, dir: dir, images: map[string]string{}, report: &Report{Version: 1, Started: time.Now().UTC(), Directory: dir, Steps: []StepReport{}}}
	if err := r.load(ctx); err != nil {
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	runErr := r.replay(ctx)
	r.report.Finished = time.Now().UTC()
	r.report.Outcome, r.report.Message = Succeeded, fmt.Sprintf("%d steps succeeded", len(r.report.Steps))
	if runErr != nil {
		r.report.Outcome, r.report.Message = Failed, runErr.Error()
	} else if step := r.nothingRestored(); step != "" {
		r.report.Outcome = RestoredNothing
		r.report.Message = fmt.Sprintf("%d steps succeeded; restored nothing: %s reported 0 objects", len(r.report.Steps), step)
	}
	cleanup := r.teardown(context.WithoutCancel(ctx))
	raw, err := json.MarshalIndent(r.report, "", "  ")
	if err != nil {
		return r.report, err
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), append(raw, '\n'), 0o600); err != nil {
		return r.report, err
	}
	return r.report, cleanup
}

// nothingRestored names the step whose count of restored objects (the procedure's restoredCount output) was "0", ""
// when no step reported one or the restore wrote objects.
func (r *run) nothingRestored() string {
	if r.c.Procedure == nil {
		return ""
	}
	output := api.RestoredCountOutput(r.c.Procedure)
	for _, s := range r.report.Steps {
		if api.NothingRestored(output, s.Outputs) {
			return fmt.Sprintf("%s-%d", s.Phase, s.Index)
		}
	}
	return ""
}

// load reads the point into the run's directory, checked against its manifest and evidence (worker.UnpackPoint, as a
// Restore's fetch does), and the catalog its restore runs from.
func (r *run) load(ctx context.Context) error {
	rawManifest, err := os.ReadFile(r.o.Manifest)
	if err != nil {
		return fmt.Errorf("the point's manifest (written beside the point by the offline restore): %w", err)
	}
	m, err := repository.ReadManifest(rawManifest)
	if err != nil {
		return err
	}
	if m.Payload.Format != repository.PointArchive {
		return fmt.Errorf("run %s holds %s, not a procedure point: only a procedure point replays", m.Run, m.Payload.Format)
	}
	r.report.DataSet, r.report.Run = strings.TrimSuffix(m.DataSet.Prefix(), "/"), m.Run
	r.outputs = repository.OutputsOf(m)
	for _, d := range []string{"point", "work", "meta", "attempts", "logs", "plans", "files", "tmp", "data", "bindings", "images"} {
		if err := os.Mkdir(filepath.Join(r.dir, d), 0o700); err != nil {
			return err
		}
	}
	r.work = filepath.Join(r.dir, "work")
	if r.o.Work != "" {
		r.work = r.o.Work
	}
	point, err := os.OpenRoot(filepath.Join(r.dir, "point"))
	if err != nil {
		return err
	}
	defer point.Close()
	meta, err := os.OpenRoot(filepath.Join(r.dir, "meta"))
	if err != nil {
		return err
	}
	defer meta.Close()
	if r.point, err = loadPoint(r.o.Point, point, meta, m.Checks); err != nil {
		return fmt.Errorf("the point %s: %w", r.o.Point, err)
	}
	files := r.point.files
	r.catalog = r.point.catalog
	rawEvidence := r.point.evidence
	if err := json.Unmarshal(rawEvidence, &r.evidence); err != nil {
		return fmt.Errorf("the point's evidence: %w", err)
	}
	if err := json.Unmarshal(r.catalog, &r.c); err != nil {
		return fmt.Errorf("the point's catalog: %w", err)
	}
	if r.c.DataSet == nil || r.c.Procedure == nil || r.c.Profile == nil {
		return errors.New("the point's catalog lacks its DataSet, procedure or target profile")
	}
	var replaced *api.StepProcedure
	if r.c, r.catalog, replaced, err = procedure.ReplaceProcedure(ctx, r.c, r.catalog, m.Run, r.o.Current.Find); err != nil {
		return err
	}
	r.report.Replaced = replaced
	if len(r.o.Set) > 0 {
		if r.c, r.catalog, err = setParameters(r.c, r.o.Set); err != nil {
			return err
		}
		r.report.Set = r.o.Set
	}
	r.report.Procedure = fmt.Sprintf("%s %s generation %d", r.c.Procedure.GetKind(), r.c.Procedure.GetName(), r.c.Procedure.GetGeneration())
	if r.replacements, err = procedure.RuntimeReplacements(ctx, r.c, r.o.Current.Find); err != nil {
		return err
	}
	r.runtimes = slices.Clone(r.c.Runtimes)
	for _, rp := range r.replacements {
		r.runtimes = append(r.runtimes, rp.Runtime)
	}
	if err := api.Decode(r.c.Procedure.Object, &r.proc, "spec"); err != nil {
		return err
	}
	if err := api.Decode(r.c.Profile.Object, &r.profile, "spec"); err != nil {
		return err
	}
	if _, err := r.phases(); err != nil {
		return err
	}
	r.report.Action = r.o.Action
	fmt.Fprintf(r.o.Out, "replaying run %s of %s (%d files): %s\n", m.Run, r.report.DataSet, files, r.report.Procedure)
	if replaced != nil {
		fmt.Fprintf(r.o.Out, "the procedure's generation %d replaces the point's frozen generation %d: %s\n", replaced.Generation, replaced.Replaces.Generation, replaced.Reason)
	}
	return nil
}

// phases are the phases the replay runs: restore and verify, the one --action names, or its extra action.
func (r *run) phases() ([]string, error) {
	switch r.o.Action {
	case "":
		return []string{"restore", "verify"}, nil
	case "restore", "verify":
		return []string{r.o.Action}, nil
	}
	phase := api.ExtraPhase(r.o.Action)
	if _, ok := api.ExtraAction(phase); !ok || len(r.proc.Actions[phase]) == 0 {
		var names []string
		for p := range r.proc.Actions {
			if name, ok := api.ExtraAction(p); ok {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return nil, fmt.Errorf("the point's procedure declares no action %s (restore, verify, or one of its extra actions: %s)", r.o.Action, strings.Join(names, ", "))
	}
	return []string{phase}, nil
}

// replay runs the prepare steps, starts the target and runs the phases, the first failure ending it. An extra action
// whose steps bind nothing works on the point alone: no prepare step and no target.
func (r *run) replay(ctx context.Context) error {
	phases, err := r.phases()
	if err != nil {
		return err
	}
	bound := false
	for _, phase := range phases {
		for _, a := range r.proc.Actions[phase] {
			bound = bound || a.Bind != ""
		}
	}
	t := target{values: map[string]string{}, bindings: map[string]map[string]string{}, network: "none"}
	if _, extra := api.ExtraAction(phases[0]); extra && !bound {
		r.report.Target = "none"
	} else {
		prepared, err := r.prepare(ctx)
		if err != nil {
			return err
		}
		if t, err = r.target(ctx, prepared); err != nil {
			return err
		}
	}
	for _, phase := range phases {
		if err := r.phase(ctx, phase, t); err != nil {
			return err
		}
	}
	return nil
}

// setParameters replaces declared parameters of the catalog's procedure with the values given, and returns the catalog
// with the procedure changed and its bytes; a parameter the procedure does not declare is refused.
func setParameters(c enrollment.CaptureCatalog, set map[string][]string) (enrollment.CaptureCatalog, []byte, error) {
	proc := c.Procedure.DeepCopy()
	declared, _, err := unstructured.NestedMap(proc.Object, "spec", "parameters")
	if err != nil {
		return c, nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(set)) {
		if _, ok := declared[name]; !ok {
			return c, nil, fmt.Errorf("--set %s: the procedure declares no parameter %s", name, name)
		}
		if err := unstructured.SetNestedStringSlice(proc.Object, set[name], "spec", "parameters", name); err != nil {
			return c, nil, err
		}
	}
	out := c
	out.Procedure = proc
	raw, err := json.Marshal(out)
	return out, raw, err
}

// target is what the restore and verify steps reach: the scalars of the profile's bindings, the keys of its
// connection bindings and the network.
type target struct {
	values   map[string]string
	bindings map[string]map[string]string
	network  string
}

// existing tells whether the person named the target: a binding or value of the profile's.
func (r *run) existing() bool {
	for name := range r.profile.Bindings {
		if _, ok := r.o.Bindings[name]; ok {
			return true
		}
		if _, ok := r.o.Values[name]; ok {
			return true
		}
	}
	return false
}

func (r *run) target(ctx context.Context, prepared map[string][]byte) (target, error) {
	t := target{values: map[string]string{}, bindings: map[string]map[string]string{}}
	switch {
	case r.existing():
		r.report.Target = "existing"
		for name, b := range r.profile.Bindings {
			if b.ConfigRef != "" {
				keys, ok := r.o.Bindings[name]
				if !ok {
					return t, fmt.Errorf("the existing target needs the binding %s (--bind %s=<file>)", name, name)
				}
				t.bindings[name] = keys
				continue
			}
			v, ok := r.o.Values[name]
			if !ok {
				return t, fmt.Errorf("the existing target needs the value %s (--value %s=<value>)", name, name)
			}
			t.values[name] = v
		}
		t.network = r.o.Network
		fmt.Fprintln(r.o.Out, "target: the existing endpoint the bindings name")
		return t, nil
	case len(r.profile.Services) == 0:
		r.report.Target = "none"
		t.network = "none"
		return t, nil
	}
	r.report.Target = "services"
	r.network = "yoink-replay-" + strings.ToLower(rand.Text()[:10])
	if err := r.o.Engine.CreateNetwork(ctx, r.network, true); err != nil {
		return t, err
	}
	t.network = r.network
	outputs := map[string]string{}
	secrets := map[string]map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(r.profile.Services)) {
		if err := r.startService(ctx, name, prepared, outputs, secrets); err != nil {
			return t, err
		}
	}
	for name, b := range r.profile.Bindings {
		if keys, ok := secrets[b.From]; ok && b.ConfigRef != "" {
			t.bindings[name] = keys
		} else if v, ok := outputs[b.From]; ok {
			t.values[name] = v
		}
	}
	return t, nil
}

// format is the environment a binding format derives from a binding's keys: variable -> key.
func (r *run) format(name string) (map[string]string, error) {
	obj, err := r.o.Current.Find(context.Background(), "ClusterBindingFormat", "", name)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, fmt.Errorf("the binding format %s: the point does not freeze binding formats, so name the current ones with --catalog", name)
	}
	var f coordinator.Format
	if err := api.Decode(obj.Object, &f, "spec"); err != nil {
		return nil, err
	}
	return f.Env, nil
}

// bound is a step's binding: its name, the keys the step's container receives as files under /bindings/<name>/ and
// the environment its format derives from them.
type bound struct {
	name string
	keys map[string]string
	env  map[string]string
	// renew keeps keys current while a step runs, for a Kubernetes API binding given as a kubeconfig; nil otherwise
	renew func(context.Context, func(map[string]string) error)
}

// bind is a step's binding of the keys the person gave: a Kubernetes API binding given as a kubeconfig reaches the
// step as its static keys with a token valid now, renewed while the step runs (kubeapi.ForStep), as a switchover's
// steps receive it, unless Refresh renews the binding already.
func (r *run) bind(ctx context.Context, name, configRef string, keys map[string]string) (*bound, error) {
	format, err := r.format(configRef)
	if err != nil {
		return nil, err
	}
	var renew func(context.Context, func(map[string]string) error)
	if r.o.Refresh[name] == nil {
		if keys, renew, err = kubeapi.ForStep(ctx, configRef, keys, r.o.Err); err != nil {
			return nil, fmt.Errorf("the binding %s: %w", name, err)
		}
	}
	env := map[string]string{}
	for variable, key := range format {
		v, ok := keys[key]
		if !ok {
			return nil, fmt.Errorf("the binding %s lacks the key %s, which its format %s sets %s from", name, key, configRef, variable)
		}
		env[variable] = v
	}
	return &bound{name: name, keys: keys, env: env, renew: renew}, nil
}

// inheritEnv names the variables of a step's binding in its request, as a Restore's release does: only when its format
// derives any; a binding of files alone names none.
func inheritEnv(request map[string]any, b *bound) {
	if len(b.env) > 0 {
		request["inheritEnv"] = slices.Sorted(maps.Keys(b.env))
	}
}

// prepare runs the procedure's prepare steps, outside the target's network, each with the binding the person named,
// and returns their secret outputs, which only this replay's own identity opens.
func (r *run) prepare(ctx context.Context) (map[string][]byte, error) {
	actions := r.proc.Actions["prepare"]
	prepared := map[string][]byte{}
	if len(actions) == 0 {
		return prepared, nil
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		return nil, err
	}
	groups, err := coordinator.PhaseGroups(r.c, "prepare", coordinator.PrepareAccount)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		tmp, err := r.private("tmp", "prepare")
		if err != nil {
			return nil, err
		}
		for i := g[0]; i < g[1]; i++ {
			a := actions[i]
			request := map[string]any{"phase": "prepare", "stepIndex": i + 1, "runID": r.report.Run, "timeout": r.o.StepTimeout.String(), "secretRecipient": identity.Recipient().String()}
			var b *bound
			if a.Bind != "" {
				decl, ok := r.proc.PrepareBindings[a.Bind]
				keys, given := r.o.Bindings[a.Bind]
				if !ok || !given {
					return nil, fmt.Errorf("prepare step %d binds %s: name its keys with --bind %s=<file>", i+1, a.Bind, a.Bind)
				}
				if b, err = r.bind(ctx, a.Bind, decl.ConfigRef, keys); err != nil {
					return nil, err
				}
				inheritEnv(request, b)
			}
			// a prepare step never sees the point: its own scratch directories, as its Job's scratch volume
			point, err := r.private("tmp", "prepare-point")
			if err != nil {
				return nil, err
			}
			work, err := r.private("tmp", "prepare-work")
			if err != nil {
				return nil, err
			}
			result, err := r.step(ctx, "prepare", i+1, request, b, r.o.Network, tmp, point, work)
			if err != nil {
				return nil, err
			}
			want := slices.Sorted(maps.Keys(a.Outputs))
			if got := slices.Sorted(maps.Keys(result.Secrets)); !slices.Equal(got, want) {
				return nil, fmt.Errorf("prepare step %d reported the secrets %v, not %v", i+1, got, want)
			}
			for name, sealed := range result.Secrets {
				plain, err := procedure.OpenSecret(sealed, identity)
				if err != nil {
					return nil, fmt.Errorf("the secret %s of prepare step %d: %w", name, i+1, err)
				}
				prepared[name] = plain
			}
		}
	}
	return prepared, nil
}

// phase runs a restore or verify phase's steps, each group of them sharing its /tmp as its Pod does.
func (r *run) phase(ctx context.Context, phase string, t target) error {
	actions := r.proc.Actions[phase]
	groups, err := coordinator.PhaseGroups(r.c, phase, coordinator.StepServiceAccount)
	if err != nil {
		return err
	}
	scalars := coordinator.PointOutputScalars(r.outputs)
	for name, v := range t.values {
		scalars["target."+name] = v
	}
	for _, g := range groups {
		tmp, err := r.private("tmp", phase)
		if err != nil {
			return err
		}
		for i := g[0]; i < g[1]; i++ {
			a := actions[i]
			request := map[string]any{"phase": phase, "stepIndex": i + 1, "runID": r.report.Run, "timeout": r.o.StepTimeout.String()}
			if len(scalars) > 0 {
				request["scalars"] = scalars
			}
			if a.Stdin != nil {
				artifact := r.proc.Artifacts[a.Stdin.Artifact]
				j := slices.IndexFunc(r.evidence, func(e procedure.Input) bool { return e.Path == artifact.Path })
				if j < 0 {
					return fmt.Errorf("the point holds no evidence of %s", artifact.Path)
				}
				request["fileEvidence"] = map[string]any{a.Stdin.Artifact: map[string]any{"bytes": r.evidence[j].Bytes, "digest": r.evidence[j].Digest}}
			}
			var b *bound
			if a.Bind != "" {
				decl, ok := r.profile.Bindings[a.Bind]
				keys, found := t.bindings[a.Bind]
				if !ok || !found || decl.ConfigRef == "" {
					return fmt.Errorf("%s step %d binds %s, which names no target connection", phase, i+1, a.Bind)
				}
				if b, err = r.bind(ctx, a.Bind, decl.ConfigRef, keys); err != nil {
					return err
				}
				inheritEnv(request, b)
			}
			if _, err := r.step(ctx, phase, i+1, request, b, t.network, tmp, filepath.Join(r.dir, "point"), r.work); err != nil {
				return err
			}
		}
	}
	return nil
}

// stepResult is what procedure-step publishes in its attempt directory.
type stepResult struct {
	StepDigest string            `json:"stepDigest"`
	Stdout     *procedure.Input  `json:"stdout"`
	Outputs    map[string]string `json:"outputs"`
	Secrets    map[string]string `json:"secrets"`
}

// step prepares one step's document from the catalog (procedure.Prepare, as a Restore's release does) and runs it in
// its runtime's image through procedure-step, as its Job's container: the plan, the point, the work and attempt
// directories, the group's /tmp, the runtime's files and writable directories, and the binding's files and
// environment.
func (r *run) step(ctx context.Context, phase string, index int, request map[string]any, b *bound, network, tmp, point, work string) (stepResult, error) {
	label := fmt.Sprintf("%s-%d", phase, index)
	rec := StepReport{Step: api.Step{Name: label, State: api.Running}, Phase: phase, Index: index}
	started := time.Now()
	result, err := r.runStep(ctx, label, request, b, network, tmp, point, work, &rec)
	finished := time.Now()
	rec.Started, rec.Finished = timeOf(started), timeOf(finished)
	rec.State, rec.Message = api.Succeeded, ""
	if err != nil {
		rec.State, rec.Message = api.Failed, err.Error()
	}
	rec.Outputs = result.Outputs
	r.report.Steps = append(r.report.Steps, rec)
	if err != nil {
		fmt.Fprintf(r.o.Out, "%s failed: %v\n", label, err)
		return result, fmt.Errorf("%s: %w", label, err)
	}
	fmt.Fprintf(r.o.Out, "%s succeeded in %s\n", label, finished.Sub(started).Round(time.Millisecond))
	return result, nil
}

func (r *run) runStep(ctx context.Context, label string, request map[string]any, b *bound, network, tmp, point, work string, rec *StepReport) (stepResult, error) {
	var result stepResult
	rawRequest, err := json.Marshal(request)
	if err != nil {
		return result, err
	}
	doc, pin, err := procedure.Prepare(r.catalog, digestOf(r.catalog), rawRequest, r.replacements)
	if err != nil {
		return result, err
	}
	frozen, err := procedure.Inspect(doc, pin)
	if err != nil {
		return result, err
	}
	rec.Digest = pin
	rec.Runtime = coordinator.StepRuntimeOf(doc, frozen.RuntimeDigest, r.replacements, r.c.Runtimes)
	image, err := r.image(ctx, frozen.RuntimeDigest)
	if err != nil {
		return result, err
	}
	rec.Image = image
	plan := filepath.Join(r.dir, "plans", label+".json")
	if err := os.WriteFile(plan, doc, 0o600); err != nil {
		return result, err
	}
	attempt := filepath.Join(r.dir, "attempts", label)
	if err := os.Mkdir(attempt, 0o700); err != nil {
		return result, err
	}
	security := coordinator.ContainerSecurity(frozen.User, frozen.Capabilities)
	c := Container{
		Name: r.name(label), Image: image, Network: network, Entrypoint: "/tools/yoink", Args: []string{"procedure-step", "--digest", pin, "--stdio-streams"}, Security: security,
		Mounts: []Mount{
			{Source: r.o.Worker, Target: "/tools/yoink", ReadOnly: true},
			{Source: plan, Target: api.PlanDir + "/step.json", ReadOnly: true},
			{Source: point, Target: "/point"},
			{Source: work, Target: "/work"},
			{Source: attempt, Target: api.AttemptDir},
			{Source: tmp, Target: "/tmp"},
		},
	}
	if f := frozen.Files; f != nil {
		dir, err := r.private("files", label)
		if err != nil {
			return result, err
		}
		for name, content := range f.Items {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o500); err != nil {
				return result, err
			}
		}
		c.Mounts = append(c.Mounts, Mount{Source: dir, Target: f.MountPath, ReadOnly: true})
	}
	for k, p := range frozen.WritablePaths {
		dir, err := r.private("tmp", fmt.Sprintf("%s-writable-%d", label, k))
		if err != nil {
			return result, err
		}
		if slices.Contains(frozen.SeedFromImage, p) {
			seed := Container{Name: r.name(label + "-seed"), Image: image, Network: "none", Entrypoint: "/tools/yoink", Args: []string{"seed-path", p, api.SeedDir}, Security: security,
				Mounts: []Mount{{Source: r.o.Worker, Target: "/tools/yoink", ReadOnly: true}, {Source: dir, Target: api.SeedDir}}}
			var seedErr bytes.Buffer
			if code, err := r.o.Engine.Run(ctx, seed, nil, io.Discard, &seedErr); err != nil || code != 0 {
				return result, fmt.Errorf("seed %s from the image: exit %d %v: %s", p, code, err, strings.TrimSpace(seedErr.String()))
			}
		}
		c.Mounts = append(c.Mounts, Mount{Source: dir, Target: p})
	}
	if b != nil && frozen.Binding != "" {
		if b.name != frozen.Binding {
			return result, fmt.Errorf("the step binds %s, the replay gave it %s", frozen.Binding, b.name)
		}
		dir, err := r.private("bindings", label)
		if err != nil {
			return result, err
		}
		if err := WriteBinding(dir, b.name, b.keys); err != nil {
			return result, err
		}
		c.Mounts = append(c.Mounts, Mount{Source: dir, Target: "/bindings/" + b.name, ReadOnly: true})
		c.Secrets = b.env
		refresh := r.o.Refresh[b.name]
		if refresh == nil {
			refresh = b.renew
		}
		if refresh != nil {
			stop := keepBinding(ctx, refresh, dir, b.name)
			defer stop()
		}
	}
	logPath := filepath.Join(r.dir, "logs", label+".log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	defer logFile.Close()
	rec.Log = logPath
	// the step's artifact streams through the step program's own standard input or output: its standard input reads
	// the artifact from the point's tar, and a capture's output becomes a file of the capture's point
	var stdin io.Reader
	if frozen.Stdin != nil {
		if r.point == nil {
			return result, fmt.Errorf("a capture step reads no artifact")
		}
		in, err := r.point.artifact(r.o.Point, frozen.Stdin.Path)
		if err != nil {
			return result, err
		}
		defer in.Close()
		stdin = in
	}
	var stdout io.Writer = io.Discard
	var wrote interface{ Result() stream.Result }
	var unpacked chan error
	var dirOut *io.PipeWriter
	if frozen.Stdout != "" && frozen.StdoutDirectory {
		// a directory artifact's tar becomes the capture point's files below the directory; a replay has no point to
		// carry a file from
		dir := filepath.Join(point, filepath.FromSlash(strings.TrimPrefix(frozen.Stdout, "/point/")))
		pr, pw := io.Pipe()
		unpacked = make(chan error, 1)
		go func() {
			_, err := dirtar.Read(pr, func(f dirtar.File, carried bool, body io.Reader) error {
				if carried {
					return fmt.Errorf("%s carries a file, which a replay has none of", f.Path)
				}
				return writeNew(filepath.Join(dir, filepath.FromSlash(f.Path)), body)
			})
			if err == nil {
				_, err = io.Copy(io.Discard, pr)
			}
			_ = pr.CloseWithError(err)
			unpacked <- err
		}()
		defer pw.Close()
		dirOut = pw
		counted := &directoryResult{c: dirtar.NewCounter()}
		wrote = counted
		stdout = io.MultiWriter(pw, counted.c)
	} else if frozen.Stdout != "" {
		out, err := os.OpenFile(filepath.Join(point, filepath.FromSlash(strings.TrimPrefix(frozen.Stdout, "/point/"))), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return result, err
		}
		defer out.Close()
		counter := stream.NewCounter()
		wrote = counter
		stdout = io.MultiWriter(out, counter)
	}
	code, err := r.o.Engine.Run(ctx, c, stdin, stdout, io.MultiWriter(logFile, r.o.Err))
	if err != nil {
		return result, fmt.Errorf("the container engine: %w", err)
	}
	if unpacked != nil {
		_ = dirOut.Close()
		if err := <-unpacked; err != nil {
			return result, fmt.Errorf("the step's directory: %w", err)
		}
	}
	rec.ExitCode = &code
	if code != 0 {
		return result, fmt.Errorf("exited with code %d (its standard error: %s)", code, logPath)
	}
	raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil {
		return result, fmt.Errorf("the step published no result: %w", err)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return result, err
	}
	if result.StepDigest != pin {
		return result, errors.New("the step's result is of another step")
	}
	if wrote != nil {
		if w := wrote.Result(); result.Stdout == nil || result.Stdout.Bytes != w.Bytes || result.Stdout.Digest != w.Digest {
			return result, errors.New("the step's artifact is not what it reported")
		}
	}
	return result, nil
}

// directoryResult is a directory artifact's tally in a replay: its read-back's length and listing digest, as the
// step's runner reports them.
type directoryResult struct{ c *dirtar.Counter }

func (d *directoryResult) Result() stream.Result {
	r, err := d.c.Result()
	if err != nil {
		return stream.Result{Error: err.Error()}
	}
	return stream.Result{Bytes: r.Bytes, Digest: r.Digest}
}

// writeNew writes body to a new file at name, making its directories.
func writeNew(name string, body io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, body)
	return errors.Join(err, f.Close())
}

// startService starts one recovery service of the target profile from its frozen declaration and runtime (or the
// current ones the point did not freeze), as a Restore's target Pod: its own entrypoint, its environment with
// generated credentials, its data on a private directory, its writable paths empty, its files read-only, on the
// network without a way out; then it waits for its readiness check and records its outputs.
func (r *run) startService(ctx context.Context, name string, prepared map[string][]byte, outputs map[string]string, secrets map[string]map[string]string) error {
	declared := r.profile.Services[name]
	kind := enrollment.ServiceKind(declared.Kind)
	rep := ServiceReport{Name: name, State: api.Running}
	fail := func(err error) error {
		rep.State, rep.Message = api.Failed, err.Error()
		r.report.Services = append(r.report.Services, rep)
		return fmt.Errorf("recovery service %s: %w", name, err)
	}
	obj, err := r.recoveryService(ctx, kind, declared.ImageRef)
	if err != nil {
		return fail(err)
	}
	var svc coordinator.ServiceSpec
	if err := api.Decode(obj.Object, &svc, "spec"); err != nil {
		return fail(err)
	}
	if err := coordinator.CheckServiceParts(kind, svc); err != nil {
		return fail(err)
	}
	if svc.Port < 1 || !strings.HasPrefix(svc.DataPath, "/") || len(svc.Readiness.Exec) == 0 {
		return fail(errors.New("a recovery service needs a port, an absolute data path and a readiness command"))
	}
	digest, capabilities, err := r.serviceDigest(ctx, kind, svc)
	if err != nil {
		return fail(err)
	}
	image, err := r.image(ctx, digest)
	if err != nil {
		return fail(err)
	}
	images := make([]string, len(svc.Containers))
	furtherCapabilities := make([][]string, len(svc.Containers))
	for i, sc := range svc.Containers {
		d, caps, err := r.serviceDigest(ctx, kind, coordinator.ServiceSpec{RuntimeRef: sc.RuntimeRef})
		furtherCapabilities[i] = caps
		if err != nil {
			return fail(fmt.Errorf("further container %s: %w", sc.Name, err))
		}
		if images[i], err = r.image(ctx, d); err != nil {
			return fail(fmt.Errorf("further container %s: %w", sc.Name, err))
		}
	}
	rep.Image = image
	// the service's credentials and certificates, generated for this replay; a certificate names the service's host
	// on the replay's network, localhost and the loopback address
	alias := "target-" + name
	credentials, err := coordinator.GenerateCertificates(svc.Certificates, []string{alias, "localhost"}, time.Now())
	if err != nil {
		return fail(err)
	}
	creds := map[string]string{}
	for k, v := range credentials {
		creds[k] = string(v)
	}
	for _, k := range svc.Credentials {
		creds[k] = rand.Text()
	}
	values := map[string]string{"service.host": alias}
	for k, v := range creds {
		values["credentials."+k] = v
	}
	declaredKeys := coordinator.CredentialKeys(svc)
	env, err := coordinator.ResolveEnv(svc.Env, creds, declaredKeys)
	if err != nil {
		return fail(err)
	}
	for _, a := range slices.Concat(svc.Args, containerArgs(svc.Containers)) {
		if strings.Contains(a, "$(") {
			return fail(fmt.Errorf("argument %q is not literal", a))
		}
	}
	rendered, err := coordinator.CredentialFiles(svc, values)
	if err != nil {
		return fail(err)
	}
	data, err := r.private("data", name)
	if err != nil {
		return fail(err)
	}
	// the data directory and the file directories, which every container of the service mounts
	shared := []Mount{{Source: data, Target: svc.DataPath}}
	for i, f := range svc.Files {
		dir, err := r.serviceFiles(name, f, prepared, rendered[i])
		if err != nil {
			return fail(fmt.Errorf("file directory %s: %w", f.Path, err))
		}
		shared = append(shared, Mount{Source: dir, Target: f.Path, ReadOnly: true})
	}
	c := Container{Name: r.name("target-" + name), Image: image, Network: r.network, Alias: alias, Args: slices.Clone(svc.Args), Security: coordinator.ContainerSecurity(0, capabilities),
		Mounts: slices.Clone(shared), Tmpfs: slices.Clone(svc.WritablePaths), Secrets: env}
	rep.Container = c.Name
	if err := r.o.Engine.Start(ctx, c); err != nil {
		return fail(err)
	}
	r.containers = append(r.containers, c.Name)
	// the further containers in the server's network namespace, as the containers of its Pod
	for i, sc := range svc.Containers {
		scEnv, err := coordinator.ResolveEnv(sc.Env, creds, declaredKeys)
		if err != nil {
			return fail(fmt.Errorf("further container %s: %w", sc.Name, err))
		}
		further := Container{Name: r.name("target-" + name + "-" + sc.Name), Image: images[i], Join: c.Name, Args: slices.Clone(sc.Args), Security: coordinator.ContainerSecurity(0, furtherCapabilities[i]),
			Mounts: slices.Clone(shared), Tmpfs: slices.Clone(sc.WritablePaths), Secrets: scEnv}
		if err := r.o.Engine.Start(ctx, further); err != nil {
			return fail(fmt.Errorf("further container %s: %w (the server: %s)", sc.Name, err, lastLines(r.o.Engine.Logs(ctx, c.Name), 10)))
		}
		// removed before the server, whose network namespace it shares
		r.containers = append([]string{further.Name}, r.containers...)
	}
	timeout, err := time.ParseDuration(svc.Readiness.Timeout)
	if err != nil || timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if err := r.ready(ctx, c.Name, svc.Readiness.Exec, timeout); err != nil {
		return fail(err)
	}
	for _, o := range slices.Sorted(maps.Keys(svc.Outputs)) {
		output := svc.Outputs[o]
		key := name + "." + o
		switch {
		case output.Value != nil:
			v, err := coordinator.ExpandTemplate(*output.Value, values)
			if err != nil {
				return fail(err)
			}
			outputs[key] = v
		case output.Binding != nil:
			keys := map[string]string{}
			for k, tmpl := range output.Binding {
				v, err := coordinator.ExpandTemplate(tmpl, values)
				if err != nil {
					return fail(err)
				}
				keys[k] = v
			}
			secrets[key] = keys
		}
	}
	rep.State = api.Succeeded
	r.report.Services = append(r.report.Services, rep)
	fmt.Fprintf(r.o.Out, "recovery service %s ready (%s)\n", name, image)
	return nil
}

// ready runs the service's readiness command until it succeeds twice in a row (a server's entrypoint may restart it
// once after it initialized), the service stops or the timeout passes.
func (r *run) ready(ctx context.Context, name string, check []string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	passed := 0
	for {
		code, err := r.o.Engine.Exec(ctx, name, check)
		if err == nil && code == 0 {
			passed++
			if passed == 2 {
				return nil
			}
		} else {
			passed = 0
		}
		if running, _ := r.o.Engine.Running(ctx, name); !running {
			return fmt.Errorf("it stopped: %s", lastLines(r.o.Engine.Logs(ctx, name), 20))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("it was not ready within %s: %s", timeout, lastLines(r.o.Engine.Logs(ctx, name), 20))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// recoveryService is the recovery service a target names, as the point's catalog froze it, else (a catalog frozen
// before services were) the current one.
func (r *run) recoveryService(ctx context.Context, kind, name string) (*unstructured.Unstructured, error) {
	ns := r.c.DataSet.GetNamespace()
	if kind != "RecoveryService" {
		ns = ""
	}
	for _, obj := range r.c.RecoveryServices {
		if obj != nil && obj.GetKind() == kind && obj.GetName() == name && obj.GetNamespace() == ns {
			return obj, nil
		}
	}
	if r.c.RecoveryServices != nil {
		return nil, fmt.Errorf("the point's catalog froze no %s %s", kind, name)
	}
	obj, err := r.o.Current.Find(ctx, kind, ns, name)
	if err == nil && obj == nil {
		err = fmt.Errorf("the point froze no recovery services and --catalog names no %s %s", kind, name)
	}
	return obj, err
}

// serviceDigest is the image of the runtime a recovery service runs: as the point froze it, unless a current runtime
// declares that image replaced, else (a point frozen before services' runtimes were) the current runtime.
func (r *run) serviceDigest(ctx context.Context, kind string, svc coordinator.ServiceSpec) (string, []string, error) {
	ref := svc.RuntimeRef
	if ref.Name == "" {
		return "", nil, errors.New("a recovery service names its runtime")
	}
	if err := enrollment.ServiceRuntimeAllowed(kind, ref.Kind); err != nil {
		return "", nil, err
	}
	ns := r.c.DataSet.GetNamespace()
	if ref.Kind == "ClusterBackupRuntime" {
		ns = ""
	}
	var rt *unstructured.Unstructured
	for _, frozen := range r.c.Runtimes {
		if frozen != nil && frozen.GetKind() == ref.Kind && frozen.GetName() == ref.Name && frozen.GetNamespace() == ns {
			rt = frozen
		}
	}
	if rt != nil {
		replacements, err := procedure.RuntimeReplacements(ctx, enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{rt}}, r.o.Current.Find)
		if err != nil {
			return "", nil, err
		}
		for _, rp := range replacements {
			r.runtimes = append(r.runtimes, rp.Runtime)
			rt = rp.Runtime
		}
	} else {
		current, err := r.o.Current.Find(ctx, ref.Kind, ns, ref.Name)
		if err != nil {
			return "", nil, err
		}
		if current == nil {
			return "", nil, fmt.Errorf("the point froze no runtime %s and --catalog names none", ref.Name)
		}
		r.runtimes = append(r.runtimes, current)
		rt = current
	}
	var spec struct {
		Image struct {
			Digest string `json:"digest"`
		} `json:"image"`
		Files        any      `json:"files"`
		Capabilities []string `json:"capabilities"`
	}
	if err := api.Decode(rt.Object, &spec, "spec"); err != nil {
		return "", nil, err
	}
	if spec.Files != nil {
		return "", nil, fmt.Errorf("the recovery service's runtime %s adds files, which only procedure steps take: a service runs its image alone", ref.Name)
	}
	return spec.Image.Digest, spec.Capabilities, nil
}

// containerArgs are the arguments of a service's further containers.
func containerArgs(containers []coordinator.ServiceContainer) []string {
	var out []string
	for _, c := range containers {
		out = append(out, c.Args...)
	}
	return out
}

// serviceFiles is a directory of a service's files: the named keys of a ConfigMap or Secret the person supplied as a
// directory, the prepare steps' secrets, or the files rendered from the service's credentials.
func (r *run) serviceFiles(service string, f coordinator.ServiceFile, prepared map[string][]byte, rendered map[string][]byte) (string, error) {
	dir, err := r.private("files", "target-"+service)
	if err != nil {
		return "", err
	}
	write := func(key string, content []byte) error {
		if strings.ContainsAny(key, "/\x00") || key == "." || key == ".." {
			return fmt.Errorf("key %q names no file", key)
		}
		return os.WriteFile(filepath.Join(dir, key), content, 0o400)
	}
	switch {
	case f.Credentials != nil:
		for _, k := range slices.Sorted(maps.Keys(rendered)) {
			if err := write(k, rendered[k]); err != nil {
				return "", err
			}
		}
	case f.Prepared != nil:
		for _, k := range f.Prepared.Keys {
			v, ok := prepared[k]
			if !ok {
				return "", fmt.Errorf("no prepare step writes the secret %q", k)
			}
			if err := write(k, v); err != nil {
				return "", err
			}
		}
	case f.ConfigMap != nil || f.Secret != nil:
		src, from, flag := f.ConfigMap, r.o.ConfigMaps, "--config-map"
		if src == nil {
			src, from, flag = f.Secret, r.o.Secrets, "--secret"
		}
		source, ok := from[src.Name]
		if !ok {
			return "", fmt.Errorf("the service mounts %s, whose contents a point never holds: name a directory of its keys with %s %s=<dir>", src.Name, flag, src.Name)
		}
		for _, k := range src.Keys {
			content, err := os.ReadFile(filepath.Join(source, filepath.Base(k)))
			if err != nil {
				return "", fmt.Errorf("%s's key %s: %w", src.Name, k, err)
			}
			if err := write(k, content); err != nil {
				return "", err
			}
		}
	default:
		return "", errors.New("names neither a ConfigMap, a Secret nor the prepared secrets")
	}
	return dir, nil
}

// private is a new directory of the run, readable only by its owner (the containers' user).
func (r *run) private(parent, name string) (string, error) {
	r.seq++
	dir := filepath.Join(r.dir, parent, fmt.Sprintf("%s-%d", name, r.seq))
	return dir, os.Mkdir(dir, 0o700)
}

// name is a container's name, unique to the run.
func (r *run) name(label string) string {
	r.seq++
	return fmt.Sprintf("%s-%s-%d", filepath.Base(r.dir), label, r.seq)
}

// teardown removes the target's containers and network and the run's plaintext, unless the person keeps them; the
// report and the steps' logs stay.
func (r *run) teardown(ctx context.Context) error {
	if r.o.Keep {
		r.report.Kept = true
		fmt.Fprintf(r.o.Out, "kept the run in %s and its target running", r.dir)
		if r.network != "" {
			fmt.Fprintf(r.o.Out, " (network %s, containers %s)", r.network, strings.Join(r.containers, ", "))
		}
		fmt.Fprintln(r.o.Out)
		return nil
	}
	var errs []error
	for _, name := range r.containers {
		errs = append(errs, r.o.Engine.Remove(ctx, name))
	}
	if r.network != "" {
		errs = append(errs, r.o.Engine.RemoveNetwork(ctx, r.network))
	}
	for _, d := range []string{"point", "work", "meta", "attempts", "plans", "files", "tmp", "data", "bindings", "images"} {
		errs = append(errs, os.RemoveAll(filepath.Join(r.dir, d)))
	}
	return errors.Join(errs...)
}

func timeOf(t time.Time) *metav1.Time {
	m := metav1.NewTime(t.UTC())
	return &m
}

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
