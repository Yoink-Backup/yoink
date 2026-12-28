package offline

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// pairs is a repeatable name=value flag.
type pairs map[string]string

func (p pairs) String() string { return "" }
func (p pairs) Set(v string) error {
	name, value, ok := strings.Cut(v, "=")
	if !ok || name == "" || value == "" {
		return fmt.Errorf("%q is no <name>=<value>", v)
	}
	if _, taken := p[name]; taken {
		return fmt.Errorf("%s is named twice", name)
	}
	p[name] = value
	return nil
}

// NewEngine finds the container engine a replay runs its steps with: podman or docker, or with "kubernetes" the
// Pods of a namespace, for a program that runs in a Pod itself (replay.KubernetesFromEnvironment); tests replace it.
var NewEngine = func(name string) (replay.Engine, error) {
	if name == "kubernetes" {
		return replay.KubernetesFromEnvironment(os.Getenv)
	}
	return replay.NewCLI(name)
}

// replayPoint runs a point's restore and verify steps on this machine (replay.Replay).
func (e *Env) replayPoint(ctx context.Context, args []string) error {
	fs := flagset.New("--offline replay", flag.ContinueOnError)
	in := fs.String("in", "", "an existing private directory on an encrypted disk, which the replay works in")
	manifest := fs.String("manifest", "", "the point's manifest; by default the .manifest.json the offline restore wrote beside the point")
	catalog := fs.String("catalog", "", "the current declarations (JSON or YAML, kubectl get -o json or a rendered chart): replacements, binding formats")
	var bundles stringList
	fs.Var(&bundles, "bundle", "an OCI layout of the retained recovery bundle, tried before any registry (repeatable, in order)")
	engine := fs.String("engine", "", "podman, docker or kubernetes (the Pods of a namespace, for a program in a Pod: YOINK_ENGINE_CLAIM, YOINK_ENGINE_ROOT, YOINK_ENGINE_NODE); by default podman, else docker, on PATH")
	worker := fs.String("worker", "", "the Linux yoink program the steps run; by default this one, on Linux")
	bindFiles, values, configMaps, secrets := pairs{}, pairs{}, pairs{}, pairs{}
	fs.Var(bindFiles, "bind", "<binding>=<directory of key files, or file of KEY=value lines>: a binding's keys, for an existing target or a prepare step, a Kubernetes API's also as a kubeconfig (repeatable)")
	fs.Var(values, "value", "<binding>=<value>: a target profile's scalar binding of an existing target (repeatable)")
	fs.Var(configMaps, "config-map", "<name>=<dir>: the files of a ConfigMap a recovery service mounts (repeatable)")
	fs.Var(secrets, "secret", "<name>=<dir>: the files of a Secret a recovery service mounts (repeatable)")
	network := fs.String("network", "", "the engine network the steps join when they reach an existing target")
	timeout := fs.Duration("step-timeout", time.Hour, "each step's deadline")
	keep := fs.Bool("keep", false, "keep the target running and the run's files, to inspect or use them")
	action := fs.String("action", "", "what to run instead of the restore and its verify: restore, verify or an extra action of the procedure (spec.actions.extra.<name>)")
	sets := pairs{}
	fs.Var(sets, "set", "<parameter>=<JSON list of strings>: a declared parameter's value for this run, recorded in the report (repeatable)")
	// the point first: --keep takes no value, so the point cannot follow the options
	var point string
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		point, rest = args[0], args[1:]
	}
	if err := e.parse(fs, rest); err != nil {
		return err
	}
	if fs.NArg() > 0 || point == "" || *in == "" {
		return usageError{errors.New("replay needs <point>.tar (an offline restore's) and --in <private directory>")}
	}
	// The step engine bind-mounts files below this directory, including a worker
	// extracted from a recovery bundle. Its host paths must be absolute.
	parent, err := filepath.Abs(*in)
	if err != nil {
		return err
	}
	if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return fmt.Errorf("--in %s is no directory", *in)
	}
	opts := replay.Options{
		Point: point, Manifest: *manifest, Parent: parent, Bundles: bundles, Worker: *worker, Values: values,
		ConfigMaps: configMaps, Secrets: secrets, Network: *network, StepTimeout: *timeout, Keep: *keep, Out: e.Out, Err: e.Err,
		Bindings: map[string]map[string]string{}, Action: *action,
	}
	if opts.Set, err = parameterValues(sets); err != nil {
		return usageError{err}
	}
	program, err := e.stepProgram(runtime.GOOS, opts.Worker, bundles, parent)
	if err != nil {
		return err
	}
	defer program.close()
	opts.Worker = program.path
	if opts.Bindings, err = bindingKeys(bindFiles); err != nil {
		return err
	}
	for _, dirs := range []pairs{configMaps, secrets} {
		for name, dir := range dirs {
			if dirs[name], err = filepath.Abs(dir); err != nil {
				return err
			}
		}
	}
	if *catalog != "" {
		raw, err := os.ReadFile(*catalog)
		if err != nil {
			return err
		}
		if opts.Current, err = replay.ParseDeclarations(raw, e.Now()); err != nil {
			return fmt.Errorf("--catalog %s: %w", *catalog, err)
		}
	}
	if opts.Engine, err = NewEngine(*engine); err != nil {
		return err
	}
	report, err := replay.Replay(ctx, opts)
	if report != nil {
		outcome := report.Outcome
		if outcome == replay.RestoredNothing {
			// a success that took nothing of the point, which the line says first
			outcome = "Succeeded, restored nothing: 0 objects"
		}
		tone := terminal.Good
		if !replay.Passed(report.Outcome) {
			tone = terminal.Bad
		}
		fmt.Fprintf(e.Out, "%s: %s; the report: %s\n", terminal.For(e.Out).Paint(tone, outcome), report.Message, filepath.Join(report.Directory, "report.json"))
		if err == nil && !replay.Passed(report.Outcome) {
			err = errors.New("the replay failed")
		}
	}
	return err
}

type stepWorker struct {
	path      string
	temporary bool
}

func (w stepWorker) close() {
	if w.temporary {
		_ = os.Remove(w.path)
	}
}

// stepProgram is the Linux yoink program the steps run: the named one; else this one on Linux; else the binary of the
// first recovery bundle that carries a Linux one, copied into the replay's directory and checked against the SHA-256
// and size its bundle.json records.
func (e *Env) stepProgram(goos, named string, bundles []string, in string) (stepWorker, error) {
	if named != "" {
		path, err := filepath.Abs(named)
		return stepWorker{path: path}, err
	}
	if goos == "linux" {
		path, err := os.Executable()
		return stepWorker{path: path}, err
	}
	for _, dir := range bundles {
		raw, err := os.ReadFile(filepath.Join(dir, runtimebundle.BundleName))
		if err != nil {
			continue
		}
		b, _, err := runtimebundle.ReadBundle(raw, "")
		if err != nil {
			return stepWorker{}, fmt.Errorf("--bundle %s: %w", dir, err)
		}
		if b.Newer() {
			terminal.Warn(e.Err, "the bundle %s is of format %d, newer than this program's; it reads what it knows", dir, b.Version)
		}
		if !strings.HasPrefix(b.Binary.Platform, "linux/") {
			continue
		}
		return copyBlob(dir, b.Binary, in)
	}
	return stepWorker{}, usageError{errors.New("the steps run a Linux yoink program: name it with --worker, or a --bundle that carries one")}
}

// copyBlob copies a bundle's file into dir as an executable, checked against its SHA-256 and size.
func copyBlob(bundle string, f runtimebundle.BundleFile, dir string) (stepWorker, error) {
	hex, ok := strings.CutPrefix(f.Digest, "sha256:")
	if !ok || strings.ContainsAny(hex, "/.") {
		return stepWorker{}, fmt.Errorf("the bundle's binary has an invalid digest %q", f.Digest)
	}
	src, err := os.Open(filepath.Join(bundle, "blobs", "sha256", hex))
	if err != nil {
		return stepWorker{}, err
	}
	defer src.Close()
	dst, err := os.CreateTemp(dir, "yoink-worker-*")
	if err != nil {
		return stepWorker{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, f.Size+1))
	if err == nil && (n != f.Size || fmt.Sprintf("sha256:%x", h.Sum(nil)) != f.Digest) {
		err = errors.New("the bundle's binary differs from its bundle.json")
	}
	if err == nil {
		err = dst.Chmod(0o700)
	}
	if err = errors.Join(err, dst.Close()); err != nil {
		_ = os.Remove(dst.Name())
		return stepWorker{}, err
	}
	return stepWorker{path: dst.Name(), temporary: true}, nil
}

// bindingKeys are the keys of the --bind bindings (readKeys): a directory of key files, the static form or a
// kubeconfig, or a file of KEY=value lines (KEY=@<file> for a value that is a file's contents).
func bindingKeys(binds pairs) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	for name, path := range binds {
		keys, err := readKeys(path)
		if err != nil {
			return nil, fmt.Errorf("--bind %s: %w", name, err)
		}
		out[name] = keys
	}
	return out, nil
}

// readKeys are a binding's keys: the files of a directory, or a file of KEY=value lines (KEY=@<file> for a value that
// is a file's contents, relative to it).
func readKeys(path string) (map[string]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	if info.IsDir() {
		entries, err := os.ReadDir(path)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(path, entry.Name()))
			if err != nil {
				return nil, err
			}
			out[entry.Name()] = string(data)
		}
		return out, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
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
			v = string(content)
		}
		out[k] = v
	}
	return out, nil
}

// parameterValues are the --set values: each a JSON list of strings, the shape a procedure's parameters have.
func parameterValues(sets pairs) (map[string][]string, error) {
	if len(sets) == 0 {
		return nil, nil
	}
	out := map[string][]string{}
	for name, raw := range sets {
		var values []string
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			return nil, fmt.Errorf("--set %s: the value is no JSON list of strings: %w", name, err)
		}
		out[name] = values
	}
	return out, nil
}
