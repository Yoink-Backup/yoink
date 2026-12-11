package switchover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/rest"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

// maxOutput is the most of a step's non-secret output the journal keeps.
const maxOutput = 64 << 10

// StepDir is where a step's files lie in the run's directory: its work directory (mounted at /work, with out/ for
// its outputs and record.json for its undo) and its runtime's files.
func (e *Engine) StepDir(ref StepRef) string {
	if dir, ok := e.stepDirs[ref]; ok {
		return dir
	}
	steps := PhaseSteps(e.o.Bundle.Plan, ref.Phase)
	n := slices.IndexFunc(steps, func(s v1alpha2.SwitchoverPlanStep) bool { return s.Name == ref.Step })
	return filepath.Join(e.o.Dir, "steps", fmt.Sprintf("%s-%02d-%s", ref.Phase, n+1, ref.Step))
}

// logPath is where the output of a step's run, check or undo command (kind) lies in the run's directory.
func (e *Engine) logPath(ref StepRef, kind string) string {
	name := filepath.Base(e.StepDir(ref))
	if kind != "run" {
		name += "-" + kind
	}
	return filepath.Join(e.o.Dir, "logs", name+".log")
}

func (e *Engine) logFile(ref StepRef, kind string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Join(e.o.Dir, "logs"), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(e.logPath(ref, kind), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// action runs an action step's run, check or undo command in its runtime's image: the runtime's files read-only at
// their mount path, the step's work directory at /work, a private /tmp, each binding's keys at /bindings/<name>
// (and its format's environment variables), on the step's network, as the platform runs a step (read-only root,
// every capability dropped but the runtime's). An optional binding that is absent (absentBinding) is left out.
func (e *Engine) action(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord, kind string) error {
	if err := e.takeLeases(ctx, &s); err != nil {
		return err
	}
	return e.runAction(ctx, ref, s, rec, kind, nil)
}

// runAction runs an action step's command once the run holds its leases (action).
func (e *Engine) runAction(ctx context.Context, ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord, kind string, evidence *evidenceTail) error {
	action := e.o.Bundle.Actions[s.ActionRef]
	if action == nil {
		return fmt.Errorf("no SwitchoverAction %s", s.ActionRef)
	}
	command := action.Spec.Run
	switch kind {
	case "check":
		command = *action.Spec.Check
	case "undo":
		command = *action.Spec.Undo
	}
	runtime := e.o.Bundle.Runtimes[action.Spec.RuntimeRef.Name]
	if runtime == nil {
		return fmt.Errorf("no ClusterBackupRuntime %s", action.Spec.RuntimeRef.Name)
	}
	params, err := parameters(action, s.With)
	if err != nil {
		return err
	}
	argv, err := expand(command.Exec, params)
	if err != nil {
		return err
	}
	if s.Where == "target" || s.Where == "source" {
		return e.inCluster(ctx, ref, s, rec, kind, action, runtime, argv)
	}
	image, err := e.image(ctx, runtime)
	if err != nil {
		return err
	}
	rec.Image = image
	dir := e.StepDir(ref)
	work := filepath.Join(dir, "work")
	for _, d := range []string{filepath.Join(work, "out")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	tmp, err := os.MkdirTemp(dir, "tmp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var user int64
	if runtime.Spec.User != nil {
		user = *runtime.Spec.User
	}
	caps := make([]string, len(runtime.Spec.Capabilities))
	for i, c := range runtime.Spec.Capabilities {
		caps[i] = string(c)
	}
	c := replay.Container{
		Name: containerName(e.Journal.ID, filepath.Base(dir), kind), Image: image, Network: network(s.Network),
		Entrypoint: argv[0], Args: argv[1:], Security: coordinator.ContainerSecurity(user, caps),
		Mounts:  []replay.Mount{{Source: work, Target: "/work"}, {Source: tmp, Target: "/tmp"}},
		Secrets: map[string]string{},
	}
	if f := runtime.Spec.Files; f != nil {
		files := filepath.Join(dir, "files")
		if err := os.MkdirAll(files, 0o700); err != nil {
			return err
		}
		for name, content := range f.Items {
			path := filepath.Join(files, name)
			_ = os.Chmod(path, 0o600)
			if err := os.WriteFile(path, []byte(content), 0o500); err != nil {
				return err
			}
		}
		c.Mounts = append(c.Mounts, replay.Mount{Source: files, Target: f.MountPath, ReadOnly: true})
	}
	bindings, err := os.MkdirTemp(dir, "bindings-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(bindings)
	for _, own := range sortedKeys(action.Spec.Bindings) {
		if why := e.absentBinding(action, s, own); why != "" {
			if err := e.logAbsent(ref, kind, why); err != nil {
				return err
			}
			continue
		}
		planName := s.Bind[own]
		step, renew, err := e.StepKeys(ctx, planName)
		if err != nil {
			return fmt.Errorf("binding %s: %w", own, err)
		}
		bdir := filepath.Join(bindings, own)
		if err := os.Mkdir(bdir, 0o700); err != nil {
			return err
		}
		if err := replay.WriteBinding(bdir, planName, step); err != nil {
			return err
		}
		c.Mounts = append(c.Mounts, replay.Mount{Source: bdir, Target: "/bindings/" + own, ReadOnly: true})
		if f := e.o.Bundle.Formats[action.Spec.Bindings[own].FormatRef]; f != nil {
			for env, key := range f.Spec.Env {
				c.Secrets[env] = step[string(key)]
			}
		}
		stop := keep(ctx, renew, func(renewed map[string]string) error { return replay.WriteBinding(bdir, planName, renewed) })
		defer stop()
	}
	timeout := time.Hour
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		timeout = s.Timeout.Duration
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	log, err := e.logFile(ref, kind)
	if err != nil {
		return err
	}
	defer log.Close()
	var output io.Writer = log
	if evidence != nil {
		output = io.MultiWriter(log, evidence)
	}
	code, err := e.o.Engine.Run(ctx, c, nil, output, io.MultiWriter(output, e.o.Err))
	if err != nil {
		return fmt.Errorf("the container engine: %w", err)
	}
	attempt := &rec.Attempts[len(rec.Attempts)-1]
	attempt.ExitCode = &code
	if code != 0 {
		return fmt.Errorf("%s exited with code %d (its output: %s)", kind, code, log.Name())
	}
	return nil
}

// evidenceTail keeps the last maxOutput bytes of one check. The container engine can
// write stdout and stderr concurrently. The caller reads the buffer after Run returns.
type evidenceTail struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *evidenceTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	p = p[max(0, n-maxOutput):]
	t.buf.Next(max(0, t.buf.Len()+len(p)-maxOutput))
	t.buf.Write(p)
	return n, nil
}

func network(name string) string {
	switch name {
	case "", "none":
		return "none"
	case "default":
		return ""
	}
	return name
}

var unsafeName = regexp.MustCompile(`[^a-z0-9-]+`)

func containerName(run, step, kind string) string {
	return unsafeName.ReplaceAllString(strings.ToLower("yoink-"+run+"-"+step+"-"+kind), "-")
}

func (e *Engine) image(ctx context.Context, rt *v1alpha2.ClusterBackupRuntime) (string, error) {
	if ref, ok := e.images[rt.Spec.Image.Digest]; ok {
		return ref, nil
	}
	raw, err := json.Marshal(rt.Spec.Image)
	if err != nil {
		return "", err
	}
	var decl replay.RuntimeImage
	if err := json.Unmarshal(raw, &decl); err != nil {
		return "", err
	}
	dir := filepath.Join(e.o.Dir, "images")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	ref, err := replay.ResolveImage(ctx, e.o.Engine, e.o.Bundles, dir, e.o.Out, decl)
	if err != nil {
		return "", err
	}
	e.images[rt.Spec.Image.Digest] = ref
	return ref, nil
}

// keys are a plan binding's keys: the files of the directory --bind named, or of a step's output.
func (e *Engine) keys(name string) (map[string][]byte, error) {
	src, ok := e.bindings[name]
	if !ok {
		for _, bd := range e.o.Bundle.Plan.Spec.Bindings {
			if bd.Name == name && bd.From != nil {
				return nil, fmt.Errorf("%s comes from output %s of %s.%s, which this run does not hold (a secret output, or a step that has not succeeded): give it with --bind %s=<dir>", name, bd.From.Output, bd.From.Phase, bd.From.Step, name)
			}
		}
		return nil, fmt.Errorf("give %s with --bind %s=<dir>", name, name)
	}
	if src.keys != nil {
		return src.keys, nil
	}
	return readKeys(src.dir)
}

// absentBinding says why a step runs without its action's binding own, empty when the step receives it (or fails for
// want of it): the binding is optional, the plan's binding it names comes from a step's output, the run holds no keys
// of it (neither from --bind nor from that output), and that step has not succeeded in this run. A succeeded step's
// secret output that the run does not hold is not absent: its value exists, and the person gives it with --bind.
func (e *Engine) absentBinding(action *v1alpha2.SwitchoverAction, s v1alpha2.SwitchoverPlanStep, own string) string {
	if !action.Spec.Bindings[own].Optional {
		return ""
	}
	planName := s.Bind[own]
	if _, held := e.bindings[planName]; held {
		return ""
	}
	for _, bd := range e.o.Bundle.Plan.Spec.Bindings {
		if bd.Name != planName || bd.From == nil {
			continue
		}
		if e.succeeded(StepRef{bd.From.Phase, bd.From.Step}) {
			return ""
		}
		return fmt.Sprintf("binding %s is optional and absent: %s comes from output %s of %s.%s, which has not succeeded in this run", own, planName, bd.From.Output, bd.From.Phase, bd.From.Step)
	}
	return ""
}

// succeeded tells whether a step of the plan succeeded in this run.
func (e *Engine) succeeded(ref StepRef) bool {
	if p := e.Journal.findPhase(ref.Phase); p != nil {
		if rec := p.findStep(ref.Step); rec != nil {
			return rec.State == Succeeded
		}
	}
	return false
}

// logAbsent writes why a step runs without a binding (absentBinding) into the step's log and the run's progress.
func (e *Engine) logAbsent(ref StepRef, kind, why string) error {
	fmt.Fprintf(e.o.Out, "%s: %s\n", ref, why)
	log, err := e.logFile(ref, kind)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(log, why)
	if cerr := log.Close(); err == nil {
		err = cerr
	}
	return err
}

// readKeys are a binding's keys: the files of a directory, or a file of KEY=value lines (KEY=@<file> for a value that
// is a file's contents, relative to it), as a replay's --bind reads them.
func readKeys(path string) (map[string][]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		out := map[string][]byte{}
		for i, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok || k == "" {
				return nil, fmt.Errorf("%s, line %d is no KEY=value", path, i+1)
			}
			if _, taken := out[k]; taken {
				return nil, fmt.Errorf("%s, line %d names %s again", path, i+1, k)
			}
			if file, ok := strings.CutPrefix(v, "@"); ok {
				if !filepath.IsAbs(file) {
					file = filepath.Join(filepath.Dir(path), file)
				}
				content, err := os.ReadFile(file)
				if err != nil {
					return nil, err
				}
				out[k] = content
				continue
			}
			out[k] = []byte(v)
		}
		return out, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(path, entry.Name()))
		if err != nil {
			return nil, err
		}
		out[entry.Name()] = data
	}
	return out, nil
}

// ReadKeys are the keys of a binding given as a directory of key files or a file of KEY=value lines.
func ReadKeys(path string) (map[string]string, error) {
	keys, err := readKeys(path)
	if err != nil {
		return nil, err
	}
	return stringKeys(keys), nil
}

// Keys are a plan binding's keys, for a step this package does not run itself.
func (e *Engine) Keys(name string) (map[string]string, error) {
	keys, err := e.keys(name)
	if err != nil {
		return nil, err
	}
	return stringKeys(keys), nil
}

// Bundle is the run's plan with its declarations.
func (e *Engine) Bundle() *Bundle { return e.o.Bundle }

// Dir is the run's directory.
func (e *Engine) Dir() string { return e.o.Dir }

// Output writes progress where the run writes it.
func (e *Engine) Output() io.Writer { return e.o.Out }

// collectOutputs reads a finished action's outputs: a plain one into the journal, a binding into the run's bindings,
// and a secret one into memory only, removed from the disk.
func (e *Engine) collectOutputs(ref StepRef, s v1alpha2.SwitchoverPlanStep, rec *StepRecord) error {
	action := e.o.Bundle.Actions[s.ActionRef]
	if action == nil {
		return nil
	}
	work := filepath.Join(e.StepDir(ref), "work")
	for _, out := range action.Spec.Outputs {
		path := filepath.Join(work, strings.TrimPrefix(out.Path, "/work/"))
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("the action wrote no output %s (%s)", out.Name, out.Path)
		}
		if out.Binding {
			keys, err := readKeys(path)
			if err != nil {
				return err
			}
			src := bindingSource{dir: path}
			if out.Secret {
				src = bindingSource{keys: keys}
				if err := os.RemoveAll(path); err != nil {
					return err
				}
			}
			for _, bd := range e.o.Bundle.Plan.Spec.Bindings {
				if bd.From != nil && bd.From.Phase == ref.Phase && bd.From.Step == ref.Step && bd.From.Output == out.Name {
					if _, given := e.o.Bind[bd.Name]; !given {
						e.bindings[bd.Name] = src
					}
				}
			}
			continue
		}
		if out.Secret {
			_ = os.RemoveAll(path)
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		summary, err := journalSummary(file)
		file.Close()
		if err != nil {
			return err
		}
		if rec.Outputs == nil {
			rec.Outputs = map[string]string{}
		}
		rec.Outputs[out.Name] = summary
	}
	return nil
}

// journalSummary retains the trimmed prefix of a plain action output.
func journalSummary(r io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxOutput))
	return string(bytes.TrimSpace(data)), err
}

// restoreOutputs makes the bindings a step that finished before a resume provided available again: those on disk;
// a secret one the person gives again.
func (e *Engine) restoreOutputs(ref StepRef, s v1alpha2.SwitchoverPlanStep, _ *StepRecord) error {
	action := e.o.Bundle.Actions[s.ActionRef]
	if s.Type != "action" || action == nil {
		return nil
	}
	work := filepath.Join(e.StepDir(ref), "work")
	for _, out := range action.Spec.Outputs {
		if !out.Binding || out.Secret {
			continue
		}
		path := filepath.Join(work, strings.TrimPrefix(out.Path, "/work/"))
		for _, bd := range e.o.Bundle.Plan.Spec.Bindings {
			if bd.From != nil && bd.From.Phase == ref.Phase && bd.From.Step == ref.Step && bd.From.Output == out.Name {
				if _, given := e.bindings[bd.Name]; !given {
					e.bindings[bd.Name] = bindingSource{dir: path}
				}
			}
		}
	}
	return nil
}

// restoreProvided makes the bindings that the run's succeeded steps provided on the disk available to a command that
// runs none of those steps again: a discard, a rollback or a retire, and a run that resumes past them.
func (e *Engine) restoreProvided() error {
	for _, phase := range allPhases {
		p := e.Journal.findPhase(phase)
		if p == nil {
			continue
		}
		for _, s := range PhaseSteps(e.o.Bundle.Plan, phase) {
			if rec := p.findStep(s.Name); rec != nil && rec.State == Succeeded {
				if err := e.restoreOutputs(StepRef{phase, s.Name}, s, rec); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// parameters are an action's parameters for a step: the step's values over the declared defaults.
func parameters(a *v1alpha2.SwitchoverAction, with map[string]apiextensionsv1.JSON) (map[string]any, error) {
	out := map[string]any{}
	for name, p := range a.Spec.Parameters {
		if p.Default != nil {
			var v any
			if err := json.Unmarshal(p.Default.Raw, &v); err != nil {
				return nil, fmt.Errorf("the default of %s: %w", name, err)
			}
			out[name] = v
		}
	}
	for _, name := range slices.Sorted(maps.Keys(with)) {
		if _, ok := a.Spec.Parameters[name]; !ok {
			return nil, fmt.Errorf("action %s has no parameter %s", a.Name, name)
		}
		var v any
		if err := json.Unmarshal(with[name].Raw, &v); err != nil {
			return nil, fmt.Errorf("parameter %s: %w", name, err)
		}
		out[name] = v
	}
	for name := range a.Spec.Parameters {
		if _, ok := out[name]; !ok {
			return nil, fmt.Errorf("action %s needs the parameter %s", a.Name, name)
		}
	}
	return out, nil
}

var reference = regexp.MustCompile(`\$\(parameters\.([A-Za-z0-9_-]+)(\[\*\])?\)`)

// expand fills an action's command with its parameters: an argument that is exactly $(parameters.<name>[*]) becomes
// the list's items, each its own argument; $(parameters.<name>) anywhere becomes the value (a string as it is,
// anything else as JSON).
func expand(exec []v1alpha2.StringUpTo8192, params map[string]any) ([]string, error) {
	var out []string
	for _, raw := range exec {
		arg := string(raw)
		if m := reference.FindStringSubmatch(arg); m != nil && m[0] == arg && m[2] != "" {
			v, ok := params[m[1]]
			if !ok {
				return nil, fmt.Errorf("the command names the parameter %s, which the action does not declare", m[1])
			}
			list, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("the command expands %s as a list, which it is not", m[1])
			}
			for _, item := range list {
				out = append(out, scalar(item))
			}
			continue
		}
		var missing string
		arg = reference.ReplaceAllStringFunc(arg, func(ref string) string {
			m := reference.FindStringSubmatch(ref)
			v, ok := params[m[1]]
			if !ok {
				missing = m[1]
				return ref
			}
			return scalar(v)
		})
		if missing != "" {
			return nil, fmt.Errorf("the command names the parameter %s, which the action does not declare", missing)
		}
		out = append(out, arg)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("the command is empty")
	}
	return out, nil
}

func scalar(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// reachable tells whether the API server of a binding answers /readyz.
func reachable(ctx context.Context, src bindingSource) bool {
	keys := src.keys
	if keys == nil {
		var err error
		if keys, err = readKeys(src.dir); err != nil {
			return false
		}
	}
	cfg, err := kubeapi.RESTConfig(stringKeys(keys))
	if err != nil {
		return false
	}
	client, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.Host, "/")+"/readyz", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// StepKeys are a plan binding's keys as a step receives them, and how the run renews them while the step runs (nil
// when they do not change): kubeapi.ForStep with the plan binding's format, so that a Kubernetes API binding given as
// a kubeconfig becomes the keys server, ca.crt, token and expires with a token valid now.
func (e *Engine) StepKeys(ctx context.Context, name string) (map[string]string, func(context.Context, func(map[string]string) error), error) {
	keys, err := e.Keys(name)
	if err != nil {
		return nil, nil, err
	}
	format := ""
	for _, b := range e.o.Bundle.Plan.Spec.Bindings {
		if b.Name == name {
			format = b.FormatRef
		}
	}
	return kubeapi.ForStep(ctx, format, keys, e.o.Err)
}

// keep runs renew (none when nil) with write while a step runs, until the returned stop, which waits for it to end.
func keep(ctx context.Context, renew func(context.Context, func(map[string]string) error), write func(map[string]string) error) (stop func()) {
	if renew == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		renew(ctx, write)
	}()
	return func() {
		cancel()
		<-done
	}
}

func stringKeys(keys map[string][]byte) map[string]string {
	out := make(map[string]string, len(keys))
	for k, v := range keys {
		out[k] = string(v)
	}
	return out
}
