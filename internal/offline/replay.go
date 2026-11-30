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

// NewEngine finds the container engine a replay runs its steps with; tests replace it.
var NewEngine = func(name string) (replay.Engine, error) { return replay.NewCLI(name) }

// replayPoint runs a point's restore and verify steps on this machine (replay.Replay).
func (e *Env) replayPoint(ctx context.Context, args []string) error {
	fs := flagset.New("replay", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	in := fs.String("in", "", "an existing private directory on an encrypted disk, which the replay works in")
	manifest := fs.String("manifest", "", "the point's manifest; by default the .manifest.json the offline restore wrote beside the point")
	catalog := fs.String("catalog", "", "the current declarations (JSON or YAML, kubectl get -o json or a rendered chart): replacements, binding formats")
	var bundles stringList
	fs.Var(&bundles, "bundle", "an OCI layout of the retained recovery bundle, tried before any registry (repeatable, in order)")
	engine := fs.String("engine", "", "podman or docker; by default podman, else docker, on PATH")
	worker := fs.String("worker", "", "the Linux yoink program the steps run; by default this one, on Linux")
	bindFiles, values, configMaps, secrets := pairs{}, pairs{}, pairs{}, pairs{}
	fs.Var(bindFiles, "bind", "<binding>=<file of KEY=value lines>: a binding's keys, for an existing target or a prepare step (repeatable)")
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
	if err := fs.Parse(rest); err != nil || fs.NArg() > 0 || point == "" || *in == "" {
		return usageError{errors.New("replay needs <point>.tar (an offline restore's) and --in <private directory>")}
	}
	if info, err := os.Stat(*in); err != nil || !info.IsDir() {
		return fmt.Errorf("--in %s is no directory", *in)
	}
	opts := replay.Options{
		Point: point, Manifest: *manifest, Parent: *in, Bundles: bundles, Worker: *worker, Values: values,
		ConfigMaps: configMaps, Secrets: secrets, Network: *network, StepTimeout: *timeout, Keep: *keep, Out: e.Out, Err: e.Err,
		Bindings: map[string]map[string]string{}, Action: *action,
	}
	var err error
	if opts.Set, err = parameterValues(sets); err != nil {
		return usageError{err}
	}
	if opts.Worker, err = e.stepProgram(runtime.GOOS, opts.Worker, bundles, *in); err != nil {
		return err
	}
	for name, file := range bindFiles {
		if opts.Bindings[name], err = readKeys(file); err != nil {
			return fmt.Errorf("--bind %s: %w", name, err)
		}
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
		fmt.Fprintf(e.Out, "%s: %s; the report: %s\n", report.Outcome, report.Message, filepath.Join(report.Directory, "report.json"))
		if err == nil && report.Outcome != replay.Succeeded {
			err = errors.New("the replay failed")
		}
	}
	return err
}

// stepProgram is the Linux yoink program the steps run: the named one; else this one on Linux; else the binary of the
// first recovery bundle that carries a Linux one, copied into the replay's directory and checked against the SHA-256
// and size its bundle.json records.
func (e *Env) stepProgram(goos, named string, bundles []string, in string) (string, error) {
	if named != "" {
		return filepath.Abs(named)
	}
	if goos == "linux" {
		return os.Executable()
	}
	for _, dir := range bundles {
		raw, err := os.ReadFile(filepath.Join(dir, runtimebundle.BundleName))
		if err != nil {
			continue
		}
		b, _, err := runtimebundle.ReadBundle(raw, "")
		if err != nil {
			return "", fmt.Errorf("--bundle %s: %w", dir, err)
		}
		if b.Newer() {
			fmt.Fprintf(e.Err, "yoink: the bundle %s is of format %d, newer than this program's; it reads what it knows\n", dir, b.Version)
		}
		if !strings.HasPrefix(b.Binary.Platform, "linux/") {
			continue
		}
		return copyBlob(dir, b.Binary, in)
	}
	return "", usageError{errors.New("the steps run a Linux yoink program: name it with --worker, or a --bundle that carries one")}
}

// copyBlob copies a bundle's file into dir as an executable, checked against its SHA-256 and size.
func copyBlob(bundle string, f runtimebundle.BundleFile, dir string) (string, error) {
	hex, ok := strings.CutPrefix(f.Digest, "sha256:")
	if !ok || strings.ContainsAny(hex, "/.") {
		return "", fmt.Errorf("the bundle's binary has an invalid digest %q", f.Digest)
	}
	src, err := os.Open(filepath.Join(bundle, "blobs", "sha256", hex))
	if err != nil {
		return "", err
	}
	defer src.Close()
	path := filepath.Join(dir, "yoink-"+hex[:12])
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, f.Size+1))
	if err = errors.Join(err, dst.Close()); err == nil && (n != f.Size || fmt.Sprintf("sha256:%x", h.Sum(nil)) != f.Digest) {
		err = errors.New("the bundle's binary differs from its bundle.json")
	}
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// readKeys reads a binding's keys: KEY=value lines, or KEY=@<file> for a value that is a file's contents (a
// certificate of several lines), relative to the keys' file; blank lines and lines starting with # are left out.
func readKeys(path string) (map[string]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	keys := map[string]string{}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("line %d is no KEY=value", i+1)
		}
		if _, taken := keys[k]; taken {
			return nil, fmt.Errorf("line %d names %s again", i+1, k)
		}
		if file, ok := strings.CutPrefix(v, "@"); ok {
			if !filepath.IsAbs(file) {
				file = filepath.Join(filepath.Dir(path), file)
			}
			content, err := os.ReadFile(file)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", i+1, err)
			}
			v = string(content)
		}
		keys[k] = v
	}
	return keys, nil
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
