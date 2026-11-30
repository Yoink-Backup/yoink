package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/procedure"
)

// CaptureOptions are a local capture's inputs: a frozen catalog (enrollment.CaptureCatalog) and the keys of its
// capture bindings, with the engine and step program a replay takes.
type CaptureOptions struct {
	Catalog  []byte
	Parent   string
	Worker   string
	Engine   Engine
	Current  *Declarations
	Bindings map[string]map[string]string
	// Network is the engine network the capture steps join, which reaches the source.
	Network     string
	StepTimeout time.Duration
	Out, Err    io.Writer
}

// Captured is a local capture's point: the directory of its files, their evidence (each file's path, length and
// SHA-256, as a seal records them) and the steps' outputs.
type Captured struct {
	Dir      string
	Evidence []procedure.Input
	Outputs  map[string]string
}

// Capture runs a catalog's capture steps on this machine, each in its runtime's image through procedure-step, as a
// capture Job runs them, and returns the point they wrote. It is how the replay's end-to-end test makes real points
// of the shipped procedures without a cluster; sealing the point is the caller's.
func Capture(ctx context.Context, o CaptureOptions) (Captured, error) {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.Err == nil {
		o.Err = io.Discard
	}
	if o.StepTimeout <= 0 {
		o.StepTimeout = time.Hour
	}
	dir, err := os.MkdirTemp(o.Parent, "yoink-capture-")
	if err != nil {
		return Captured{}, err
	}
	r := &run{o: Options{Engine: o.Engine, Worker: o.Worker, Current: o.Current, StepTimeout: o.StepTimeout, Out: o.Out, Err: o.Err},
		dir: dir, images: map[string]string{}, report: &Report{Run: "capture"}, catalog: o.Catalog}
	if r.o.Current == nil {
		r.o.Current = &Declarations{}
	}
	for _, d := range []string{"point", "work", "attempts", "logs", "plans", "files", "tmp", "bindings", "images"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			return Captured{}, err
		}
	}
	if err := json.Unmarshal(o.Catalog, &r.c); err != nil || r.c.Procedure == nil {
		return Captured{}, errors.Join(errors.New("the catalog names no procedure"), err)
	}
	r.runtimes = r.c.Runtimes
	if err := api.Decode(r.c.Procedure.Object, &r.proc, "spec"); err != nil {
		return Captured{}, err
	}
	actions := r.proc.Actions["capture"]
	groups, err := coordinator.PhaseGroups(r.c, "capture", coordinator.StepServiceAccount)
	if err != nil {
		return Captured{}, err
	}
	scalars, evidence := map[string]string{}, map[string]map[string]any{}
	point := filepath.Join(dir, "point")
	outputs := map[string]string{}
	for _, g := range groups {
		tmp, err := r.private("tmp", "capture")
		if err != nil {
			return Captured{}, err
		}
		for i := g[0]; i < g[1]; i++ {
			a := actions[i]
			request := map[string]any{"phase": "capture", "stepIndex": i + 1, "runID": "capture", "timeout": o.StepTimeout.String()}
			if len(scalars) > 0 {
				request["scalars"] = maps.Clone(scalars)
			}
			if len(evidence) > 0 {
				request["fileEvidence"] = maps.Clone(evidence)
			}
			var b *bound
			if a.Bind != "" {
				decl, ok := r.proc.CaptureBindings[a.Bind]
				keys, given := o.Bindings[a.Bind]
				if !ok || !given {
					return Captured{}, fmt.Errorf("capture step %d binds %s, whose keys the capture lacks", i+1, a.Bind)
				}
				if b, err = r.bind(a.Bind, decl.ConfigRef, keys); err != nil {
					return Captured{}, err
				}
				request["inheritEnv"] = slices.Sorted(maps.Keys(b.env))
			}
			result, err := r.step(ctx, "capture", i+1, request, b, o.Network, tmp, point, filepath.Join(dir, "work"))
			if err != nil {
				return Captured{}, err
			}
			for k, v := range result.Outputs {
				scalars["point.outputs."+k], outputs[k] = v, v
			}
			if result.Stdout != nil {
				for name, art := range r.proc.Artifacts {
					if art.Path == result.Stdout.Path {
						evidence[name] = map[string]any{"bytes": result.Stdout.Bytes, "digest": result.Stdout.Digest}
					}
				}
			}
		}
	}
	files, err := pointEvidence(point)
	return Captured{Dir: point, Evidence: files, Outputs: outputs}, err
}

// pointEvidence is every regular file of a point directory with its length and SHA-256, as /point/<path>.
func pointEvidence(dir string) ([]procedure.Input, error) {
	var out []procedure.Input
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is no regular file", p)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		out = append(out, procedure.Input{Path: "/point/" + filepath.ToSlash(rel), Bytes: n, Digest: fmt.Sprintf("sha256:%x", h.Sum(nil))})
		return nil
	})
	return out, err
}
