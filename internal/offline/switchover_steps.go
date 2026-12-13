package offline

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// SwitchoverSteps runs a switchover's procedure steps (switchover.StepRunner): each fetches its point with the
// offline restore, once per run, and replays the named action of the point's frozen procedure (or the current
// declaration that replaces it) against the clusters its bindings name, as `--offline replay --action` does.
type SwitchoverSteps struct {
	Env *Env
	// Points are points restored before, by data set (<namespace>/<data set>), which the run takes instead of
	// fetching them (--point).
	Points map[string]string
	// Identity is the file with the escrowed key the offline restore decrypts with; asked for when empty.
	Identity string
	// Master is the file with the source's restore master the offline restore decrypts with instead of Identity.
	Master string
	// Stores are the recovery store options of the offline restore (--bucket, --object-bucket, --region-endpoint), from
	// the plan's repositories.
	Stores []string
	// Current are the declarations as they are now (--catalog): the procedures' extra actions and replacements.
	Current *replay.Declarations
	Worker  string
	Bundles []string
	Engine  replay.Engine
	// StepTimeout bounds each step of a replay.
	StepTimeout time.Duration
	// Dynamic builds the client a backup step asks the source with; nil: the binding's API server.
	Dynamic func(keys map[string]string) (dynamic.Interface, error)
	// PollInterval is how often a backup step looks at its Backups and a data step at its Restores; 5 s when zero.
	PollInterval time.Duration
	// PointID finds a source data set's point by run (the newest when empty); nil: the plan's repositories, read with
	// the data step's reader binding.
	PointID func(ctx context.Context, cluster, dataSet, run string) (string, error)
	// Classify classifies a point in dir under the plan's object settings; nil: the point's procedure's extra action
	// classify, replayed with Worker in Engine.
	Classify func(ctx context.Context, b *switchover.Bundle, point, dir string) (map[string]any, error)
}

// Compare only fields in the request. Admission and the controller add other
// fields to the live Backup or Restore.
func matchesStepRequest(request, live *unstructured.Unstructured) error {
	if !equality.Semantic.DeepDerivative(request.Object, live.Object) {
		return fmt.Errorf("the %s %s/%s differs from the request for this switchover step", request.GetKind(), request.GetNamespace(), request.GetName())
	}
	return nil
}

// RunStep runs one procedure, data or backup step.
func (r *SwitchoverSteps) RunStep(ctx context.Context, e *switchover.Engine, ref switchover.StepRef, s v1alpha2.SwitchoverPlanStep, rec *switchover.StepRecord) error {
	switch s.Type {
	case "backup":
		return r.backupStep(ctx, e, ref, s, rec)
	case "data":
		return r.dataStep(ctx, e, ref, s, rec)
	case "reset":
		return r.resetStep(ctx, e, ref, s, rec)
	case "procedure":
	default:
		return fmt.Errorf("this program runs no %s step yet", s.Type)
	}
	point, work, err := r.point(ctx, e, s.DataSet, s.Point)
	if err != nil {
		return err
	}
	bindings := map[string]map[string]string{}
	refresh := map[string]func(context.Context, func(map[string]string) error){}
	for own, planName := range s.Bind {
		// a kubeconfig's step gets the static keys with the token of the moment, which the replay renews
		keys, renew, err := e.StepKeys(ctx, planName)
		if err != nil {
			return fmt.Errorf("binding %s: %w", own, err)
		}
		bindings[own] = keys
		if renew != nil {
			refresh[own] = renew
		}
	}
	network := s.Network
	switch {
	case network == "" && len(s.Bind) == 0, network == "none":
		network = "none"
	case network == "default":
		network = ""
	}
	dir := filepath.Join(e.StepDir(ref), "replay")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(work, 0o700); err != nil {
		return err
	}
	set, err := r.parameters(e, s, work)
	if err != nil {
		return err
	}
	worker, err := r.Env.stepProgram(runtime.GOOS, r.Worker, r.Bundles, dir)
	if err != nil {
		return err
	}
	defer worker.close()
	timeout := r.StepTimeout
	if s.Timeout != nil && s.Timeout.Duration > 0 {
		timeout = s.Timeout.Duration
	}
	if timeout == 0 {
		timeout = time.Hour
	}
	report, err := replay.Replay(ctx, replay.Options{
		Point: point, Parent: dir, Current: r.Current, Bundles: r.Bundles, Worker: worker.path, Bindings: bindings, Refresh: refresh,
		Network: network, StepTimeout: timeout, Action: s.Action, Set: set, Keep: true, Engine: r.Engine, Work: work,
		Out: e.Output(), Err: r.Env.Err,
	})
	if report != nil {
		if outcome := procedureOutcome(report, s, rec); err == nil {
			err = outcome
		}
	}
	return err
}

// procedureOutcome records a procedure step's replay on its record: the report and its outcome, and the reason of a
// restore that restored nothing (api.RestoredNothing), which fails the step when the plan's step requires restored
// objects (requireRestored). A failed replay fails the step.
func procedureOutcome(report *replay.Report, s v1alpha2.SwitchoverPlanStep, rec *switchover.StepRecord) error {
	if rec.Outputs == nil {
		rec.Outputs = map[string]string{}
	}
	rec.Outputs["report"] = filepath.Join(report.Directory, "report.json")
	rec.Outputs["outcome"] = report.Outcome
	switch {
	case report.Outcome == replay.RestoredNothing && s.RequireRestored:
		return fmt.Errorf("the replay of %s %s, and the step requires restored objects (requireRestored)", s.Action, report.Message)
	case report.Outcome == replay.RestoredNothing:
		_, restored, _ := strings.Cut(report.Message, "; ")
		rec.Reason, rec.Message = api.RestoredNothing, restored
	case report.Outcome != replay.Succeeded:
		return fmt.Errorf("the replay of %s: %s", s.Action, report.Message)
	}
	return nil
}

// parameters are the step's parameters: for a procedure step on the plan's objects' data set the object settings
// (objectSettings, with the run's ID), and the step's own set over them.
func (r *SwitchoverSteps) parameters(e *switchover.Engine, s v1alpha2.SwitchoverPlanStep, work string) (map[string][]string, error) {
	set := map[string][]string{}
	if objects := e.Bundle().Plan.Spec.Objects; objects != nil && objects.DataSet == s.DataSet {
		var err error
		if set, err = objectSettings(e.Bundle(), work, e.Journal.ID); err != nil {
			return nil, err
		}
	}
	for name, values := range s.Set {
		args := make([]string, len(values))
		for i, v := range values {
			args[i] = string(v)
		}
		set[name] = args
	}
	return set, nil
}

// objectSettings are the plan's object settings as the values of the parameters its objects name (spec.objects.
// parameters): the policy documents' paths as the step sees them (PolicyArgs, writing the plan's own documents into
// work), the mode, what happens to unmatched objects (fail when the plan says nothing) and, when run is not empty, the
// run's ID. A setting whose parameter the plan does not name is left out.
func objectSettings(b *switchover.Bundle, work, run string) (map[string][]string, error) {
	set := map[string][]string{}
	spec := b.Plan.Spec
	if spec.Objects == nil || spec.Objects.Parameters == nil {
		return set, nil
	}
	names := spec.Objects.Parameters
	if names.Policy != "" {
		policy, err := b.PolicyArgs(work)
		if err != nil {
			return nil, err
		}
		set[names.Policy] = policy
	}
	if names.Mode != "" {
		set[names.Mode] = []string{spec.Mode}
	}
	if names.Unmatched != "" {
		set[names.Unmatched] = []string{cmp.Or(spec.Objects.Unmatched, "fail")}
	}
	if names.Run != "" && run != "" {
		set[names.Run] = []string{run}
	}
	return set, nil
}

// point selects the procedure archive and the work directory shared by its restore and verify steps.
func (r *SwitchoverSteps) point(ctx context.Context, e *switchover.Engine, dataSet, which string) (string, string, error) {
	if which == "" {
		which = "latest"
	}
	key := strings.ReplaceAll(dataSet, "/", "_") + "-" + which
	if path, ok := r.Points[dataSet]; ok {
		return path, filepath.Join(e.Dir(), "work", key), nil
	}
	run := ""
	switch which {
	case "latest":
	case "final":
		run = e.Journal.Source.Points[dataSet]
		if run == "" {
			return "", "", fmt.Errorf("the run has taken no final point of %s yet", dataSet)
		}
		if _, err := repository.RunTime(run); err != nil {
			return "", "", err
		}
		// Earlier versions shared one final archive and work directory. Resume
		// there only if that archive is the backup now recorded in the journal.
		archive := restoreFilePrefix(e.Bundle().Plan.Spec.Source.Cluster, dataSet) + run + ".tar"
		old, _, err := cachedTar(filepath.Join(e.Dir(), "points", key))
		if err != nil {
			return "", "", err
		}
		if filepath.Base(old) != archive {
			key += "-" + run
		}
	default:
		run = which
	}
	path, err := r.fetch(ctx, e, dataSet, run, filepath.Join(e.Dir(), "points", key))
	return path, filepath.Join(e.Dir(), "work", key), err
}

// CheckObjects classifies, before a new run provisions anything, the newest point of the plan's objects' data set
// with its check (spec.objects.check) under the plan's object settings, as `switchover plan --point` does: a point the object restore would refuse
// (an object no class takes under unmatched fail, a failed transform) stops the run before it builds the target, not
// mid-restore. It checks a copy of its own (the restore takes the newest point when it runs) or the point --point
// gives, and nothing for a plan whose object restore takes another point (final, a run's). Each attempt works in a
// fresh directory of the run's, removed when it ends.
func (r *SwitchoverSteps) CheckObjects(ctx context.Context, e *switchover.Engine) error {
	plan := e.Bundle().Plan
	dataSet, ok := newestObjectsChecked(plan)
	if !ok {
		return nil
	}
	// each attempt checks in a directory of its own, which it removes: a resume after a refused check checks the
	// newest point as it is then, and no work file of an earlier attempt stops it
	dir, err := os.MkdirTemp(e.Dir(), "check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	point, ok := r.Points[dataSet]
	if !ok {
		if point, err = r.fetchOf(ctx, plan.Spec.Source.Cluster, dataSet, "", filepath.Join(dir, "point")); err != nil {
			return err
		}
	}
	c, err := r.classify(ctx, e.Bundle(), point, dir)
	if err != nil {
		return fmt.Errorf("the classify of %s's newest point: %w", dataSet, err)
	}
	unmatched := ""
	if plan.Spec.Objects != nil {
		unmatched = plan.Spec.Objects.Unmatched
	}
	if problems := switchover.ClassificationProblems(unmatched, c); len(problems) > 0 {
		return fmt.Errorf("the newest point of %s does not restore under the plan's policy (%d problems; switchover plan --point shows them): %s",
			dataSet, len(problems), strings.Join(problems, "; "))
	}
	return nil
}

// classify classifies a point in dir (Classify), by default with the plan's objects' check.
func (r *SwitchoverSteps) classify(ctx context.Context, b *switchover.Bundle, point, dir string) (map[string]any, error) {
	if r.Classify != nil {
		return r.Classify(ctx, b, point, dir)
	}
	worker, err := r.Env.stepProgram(runtime.GOOS, r.Worker, r.Bundles, dir)
	if err != nil {
		return nil, err
	}
	defer worker.close()
	return classifyPoint(ctx, b, point, dir, worker.path, r.Current, r.Engine, r.Env.Err)
}

// newestObjectsChecked is the plan's objects' data set when the plan declares a check of its points and its object
// restore takes the newest point, the one a run's early check (CheckObjects) and switchover plan classify ahead; false
// for a plan without a check or whose object restore takes another point (final, a run's).
func newestObjectsChecked(plan *v1alpha2.SwitchoverPlan) (string, bool) {
	objects := plan.Spec.Objects
	if objects == nil || objects.Check == nil {
		return "", false
	}
	step, ok := objectRestore(plan, objects.DataSet)
	if !ok || (step.Point != "" && step.Point != "latest") {
		return "", false
	}
	return objects.DataSet, true
}

// objectRestore is the first procedure step of the run's phases on the data set.
func objectRestore(plan *v1alpha2.SwitchoverPlan, dataSet string) (v1alpha2.SwitchoverPlanStep, bool) {
	for _, phase := range switchover.Phases {
		for _, s := range switchover.PhaseSteps(plan, phase) {
			if s.Type == "procedure" && s.DataSet == dataSet {
				return s, true
			}
		}
	}
	return v1alpha2.SwitchoverPlanStep{}, false
}

// StoreArgs are the offline restore's store options for a plan's repositories.
func StoreArgs(repos []v1alpha2.SwitchoverPlanRepository) []string {
	var out []string
	endpoints := map[string]bool{}
	for _, repo := range repos {
		out = append(out, "--bucket", repo.Bucket)
		region, _, _ := strings.Cut(repo.Bucket, "/")
		if repo.ObjectBucket != "" {
			out = append(out, "--object-bucket", repo.ObjectBucket)
		}
		if repo.Endpoint != "" && !endpoints[region] {
			endpoints[region] = true
			out = append(out, "--region-endpoint", region+"="+repo.Endpoint)
		}
	}
	return out
}
