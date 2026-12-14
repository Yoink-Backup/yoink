package offline

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// switchoverCommand runs one switchover command (internal/switchover): plan, run, rerun, status, rollback, retire,
// discard, abandon or release-lease.
func (e *Env) switchoverCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{errors.New("switchover needs a command: plan, run, rerun, status, rollback, retire, discard, abandon or release-lease")}
	}
	switch args[0] {
	case "plan":
		return e.switchoverPlan(ctx, args[1:])
	case "run", "rerun", "rollback", "retire", "discard", "abandon":
		return e.switchoverRun(ctx, args[0], args[1:])
	case "status":
		return e.switchoverStatus(args[1:])
	case switchover.ReleaseLeaseCommand:
		return e.switchoverReleaseLease(ctx, args[1:])
	}
	return usageError{fmt.Errorf("switchover has no command %q", args[0])}
}

func (e *Env) switchoverPlan(ctx context.Context, args []string) error {
	fs := flagset.New("switchover plan", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var plans stringList
	fs.Var(&plans, "plan", "a file of the plan, its actions, runtimes and binding formats (YAML or JSON; repeatable)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	point := fs.String("point", "", "a point of the plan's objects' data set (an offline restore's .tar) to classify with the objects' check under the plan's policy; by default the newest point, fetched as a new run's early check does; none: classify no point")
	identity := fs.String("identity", "", "a file with the escrowed key the newest point is fetched with; without it and --master the key is asked for")
	master := fs.String("master", "", "a file with the source's restore master the newest point is fetched with, instead of --identity")
	catalog := fs.String("catalog", "", "the current declarations (JSON or YAML): procedures' extra actions and replacements")
	worker := fs.String("worker", "", "the Linux yoink program the classify step runs; by default this one, on Linux")
	engine := fs.String("engine", "", "podman, docker or kubernetes (the Pods of a namespace, for a program in a Pod: YOINK_ENGINE_CLAIM, YOINK_ENGINE_ROOT, YOINK_ENGINE_NODE); by default podman, else docker, on PATH")
	binds := pairs{}
	fs.Var(binds, "bind", "<binding>=<directory of key files>: the source's or target's API binding, whose cluster's Yoink! is checked against this program's (repeatable)")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || len(plans) == 0 {
		return usageError{errors.New("switchover plan needs --plan <file> (repeatable)")}
	}
	if *identity != "" && *master != "" {
		return usageError{errors.New("choose either --identity or --master")}
	}
	b, err := switchover.Load(plans)
	if err != nil {
		return err
	}
	r := switchover.Report(b)
	r.Problems = append(r.Problems, e.compatProblems(ctx, b, binds)...)
	classified := *point
	if classified == "" {
		var done func()
		classified, done, err = e.newestObjectsPoint(ctx, b, decryptKeys{identity: *identity, master: *master})
		if err != nil {
			r.Problems = append(r.Problems, "classify: "+err.Error())
		}
		defer done()
	}
	if classified != "" && classified != "none" {
		if r.Classification, err = e.classify(b, classified, *catalog, *worker, *engine); err != nil {
			r.Problems = append(r.Problems, "classify: "+err.Error())
		} else {
			r.Problems = append(r.Problems, switchover.ClassificationProblems(r.Unmatched, r.Classification)...)
		}
	}
	if *asJSON {
		enc := json.NewEncoder(e.Out)
		enc.SetIndent("", " ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	} else {
		r.WriteText(e.Out)
	}
	if len(r.Problems) > 0 {
		return fmt.Errorf("the plan cannot run: %d problems", len(r.Problems))
	}
	return nil
}

func (e *Env) switchoverRun(ctx context.Context, command string, args []string) error {
	fs := flagset.New("switchover "+command, flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var plans, bundles stringList
	fs.Var(&plans, "plan", "a file of the plan, its actions, runtimes and binding formats (repeatable)")
	in := fs.String("in", "", "the run's private directory on an encrypted disk: empty for a new run, the run's to resume")
	until := fs.String("until", "", "the last phase to run (provision, reset in a rerun's attempt, restore, precheck, freeze, activate or verify)")
	binds, confirms, resolves := pairs{}, pairs{}, pairs{}
	fs.Var(binds, "bind", "<binding>=<directory of key files>: a binding of the plan (repeatable)")
	fs.Var(confirms, "confirm", "<phase>.<step>=<phrase> (rerun=<phrase> for a rerun's): a confirmation given ahead, for a run another tool drives (repeatable)")
	fs.Var(resolves, "resolve", "<phase>.<step>=done|redo: whether an interrupted step that cannot tell took effect (repeatable)")
	fs.Var(&bundles, "bundle", "an OCI layout of the recovery bundle, tried before any registry (repeatable, in order)")
	engine := fs.String("engine", "", "podman, docker or kubernetes (the Pods of a namespace, for a program in a Pod: YOINK_ENGINE_CLAIM, YOINK_ENGINE_ROOT, YOINK_ENGINE_NODE); by default podman, else docker, on PATH")
	accept := fs.Bool("accept-plan-change", false, "take a plan that changed in steps the run has not done; for rollback and discard also in steps that completed and in failed actions with an undo")
	leaseNamespace := fs.String("lease-namespace", "kube-system", "the namespace of the Lease that holds each cluster for the run; empty takes none")
	leaseDuration := fs.Duration("lease-duration", switchover.DefaultLeaseDuration, "how long a Lease holds a cluster after the run's last renewal, which it renews every minute while a command runs; another run takes over a Lease not renewed for that long")
	points := pairs{}
	fs.Var(points, "point", "<namespace>/<data set>=<point>.tar: a point restored before (--offline restore), taken instead of fetching it (repeatable)")
	identity := fs.String("identity", "", "a file with the escrowed key the points are fetched with; without it and --master the key is asked for")
	master := fs.String("master", "", "a file with the source's restore master the points are fetched with, instead of --identity")
	catalog := fs.String("catalog", "", "the current declarations (JSON or YAML): procedures' extra actions and replacements")
	worker := fs.String("worker", "", "the Linux yoink program the procedure steps run; by default this one, on Linux")
	var leaveEffects, keepGoing *bool
	switch command {
	case "abandon":
		leaveEffects = fs.Bool("leave-effects", false, "abandon a run whose actions' effects no undo took back, and record them")
	case "run", "rerun":
		keepGoing = fs.Bool("keep-going", false, "go on past a failed check with the checks after it, up to the next step that may change something, and name every failure at the end")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || len(plans) == 0 || *in == "" {
		return usageError{fmt.Errorf("switchover %s needs --plan <file> and --in <private directory>", command)}
	}
	if *identity != "" && *master != "" {
		return usageError{errors.New("choose either --identity or --master")}
	}
	if err := checkLeaseDuration(*leaseDuration); err != nil {
		return err
	}
	b, err := switchover.Load(plans)
	if err != nil {
		return err
	}
	if problems := switchover.Validate(b); len(problems) > 0 {
		return fmt.Errorf("the plan cannot run (switchover plan shows why): %s", strings.Join(problems, "; "))
	}
	var cli replay.Engine
	if command != "abandon" {
		// an abandon runs no container
		if cli, err = NewEngine(*engine); err != nil {
			return err
		}
	}
	now := e.Now
	if now == nil {
		now = time.Now
	}
	who := "unknown"
	if u, err := user.Current(); err == nil {
		who = u.Username
	}
	o := switchover.Options{
		Bundle: b, Dir: *in, Until: *until, Build: e.Version, Bind: binds, Engine: cli, Bundles: bundles, Out: e.Out, Err: e.Err,
		Confirm: &terminal{in: bufio.NewReader(cmpReader(e.In)), out: e.Err, given: confirms, who: who}, Person: who, Now: now,
		Resolve: resolves, AcceptPlanChange: *accept, KeepGoing: keepGoing != nil && *keepGoing, Command: command, Records: switchover.KubernetesRecords{},
		Compat: switchover.KubernetesCompat{Version: e.Version}, DrillTarget: switchover.KubernetesDrillTarget{},
	}
	steps := &SwitchoverSteps{Env: e, Points: points, Identity: *identity, Master: *master, Stores: StoreArgs(b.Plan.Spec.Repositories), Worker: *worker, Bundles: bundles, Engine: cli}
	if *catalog != "" {
		raw, err := os.ReadFile(*catalog)
		if err != nil {
			return err
		}
		if steps.Current, err = replay.ParseDeclarations(raw, now()); err != nil {
			return fmt.Errorf("--catalog %s: %w", *catalog, err)
		}
	}
	o.Procedures = steps
	if *leaseNamespace != "" {
		o.Leases = switchover.KubernetesLease{Namespace: *leaseNamespace, Duration: *leaseDuration, Now: now}
	}
	run, err := switchover.Open(o)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "run %s of the plan %s in %s\n", run.Journal.ID, b.Plan.Name, *in)
	switch command {
	case "rollback":
		err = run.Rollback(ctx)
	case "retire":
		err = run.Retire(ctx)
	case "discard":
		err = run.Discard(ctx)
	case "abandon":
		err = run.Abandon(ctx, *leaveEffects)
	case "rerun":
		err = run.Rerun(ctx)
	default:
		err = run.Run(ctx)
	}
	// the record's last copies go out, also after a signal: a console shows how the command left the run
	run.Close(30 * time.Second)
	fmt.Fprintf(e.Out, "run %s: %s\n", run.Journal.ID, run.Journal.Outcome)
	// a step that succeeded with a reason to note, such as a restore that restored nothing, is named again at the end
	for _, p := range run.Journal.Phases {
		for _, s := range p.Steps {
			if s.Reason != "" && s.State == switchover.Succeeded {
				fmt.Fprintf(e.Out, "  %s.%s: succeeded, %s\n", p.Name, s.Name, s.Message)
			}
		}
	}
	printFailures(e.Out, run.Failures())
	return err
}

// checkLeaseDuration refuses a lease duration that does not span MinLeaseRenewals renewals, which would let another
// run take over the Lease of a live run whose renewals failed a few times.
func checkLeaseDuration(d time.Duration) error {
	if least := switchover.MinLeaseRenewals * switchover.DefaultLeaseRenewEvery; d < least {
		return usageError{fmt.Errorf("--lease-duration %s is below %s, %d renewals of a live run", d, least, switchover.MinLeaseRenewals)}
	}
	return nil
}

// switchoverReleaseLease gives back a run's leases without ending the run: with --in, those the run's journal records
// (switchover.ReleaseLeases); with --run, for a run whose directory is gone, the Lease in each cluster given with
// --bind that the run holds. A Lease another run holds is left alone and named.
func (e *Env) switchoverReleaseLease(ctx context.Context, args []string) error {
	fs := flagset.New("switchover release-lease", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var plans stringList
	fs.Var(&plans, "plan", "with --in: a file of the run's plan, its actions, runtimes and binding formats (repeatable)")
	in := fs.String("in", "", "the run's directory: give back every lease its journal records")
	run := fs.String("run", "", "the ID of a run whose directory is gone: give back its Lease in each cluster given with --bind")
	binds := pairs{}
	fs.Var(binds, "bind", "<binding>=<directory of key files>: with --in a binding of the plan, with --run the API binding of a cluster (repeatable)")
	leaseNamespace := fs.String("lease-namespace", "kube-system", "the namespace of the Lease")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || (*in == "") == (*run == "") {
		return usageError{errors.New("switchover release-lease needs either --plan <file> and --in <run directory>, or --run <run ID> and --bind <binding>=<directory>")}
	}
	now := e.Now
	if now == nil {
		now = time.Now
	}
	leases := switchover.KubernetesLease{Namespace: *leaseNamespace, Now: now}
	if *run == "" {
		if len(plans) == 0 {
			return usageError{errors.New("switchover release-lease --in needs the run's --plan <file>")}
		}
		b, err := switchover.Load(plans)
		if err != nil {
			return err
		}
		r, err := switchover.Open(switchover.Options{
			Bundle: b, Dir: *in, Build: e.Version, Bind: binds, Out: e.Out, Err: e.Err, Now: now, Command: switchover.ReleaseLeaseCommand, Leases: leases,
		})
		if err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "run %s of the plan %s in %s\n", r.Journal.ID, b.Plan.Name, *in)
		return r.ReleaseLeases(ctx)
	}
	if len(binds) == 0 {
		return usageError{errors.New("switchover release-lease --run needs the clusters' API bindings: --bind <binding>=<directory>")}
	}
	var failed []string
	for _, name := range slices.Sorted(maps.Keys(binds)) {
		if err := releaseRunLease(ctx, e.Out, leases, name, binds[name], *run); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", name, err))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("the leases of the run %s stay in the clusters of %s", *run, strings.Join(failed, "; "))
	}
	return nil
}

// releaseRunLease gives back the Lease in the cluster of one API binding if the run holds it, and says what it found.
func releaseRunLease(ctx context.Context, out io.Writer, leases switchover.KubernetesLease, name, dir, run string) error {
	held, err := leases.Held(ctx, dir)
	switch {
	case err != nil:
		return err
	case held == nil:
		fmt.Fprintf(out, "%s: no Lease %s/%s\n", name, leases.Namespace, switchover.LeaseName)
		return nil
	case held.Run != run:
		fmt.Fprintf(out, "%s: left the Lease %s/%s alone: %s holds it\n", name, leases.Namespace, switchover.LeaseName, held.Identity)
		return nil
	}
	if err := leases.Release(ctx, dir, run); err != nil {
		return err
	}
	renewed := "never renewed"
	if !held.Renewed.IsZero() {
		renewed = "renewed " + held.Renewed.UTC().Format(time.RFC3339)
	}
	fmt.Fprintf(out, "%s: gave back the Lease %s/%s of %s, %s\n", name, leases.Namespace, switchover.LeaseName, held.Identity, renewed)
	return nil
}

// printFailures names every step the journal records as failed, with its error and its log.
func printFailures(w io.Writer, failures []switchover.StepFailure) {
	for _, f := range failures {
		line := fmt.Sprintf("  %s: failed: %s", f.Step, f.Error)
		if f.Log != "" {
			line += "\n    log: " + f.Log
		}
		fmt.Fprintln(w, line)
	}
}

// compatProblems checks the clusters of the plan's API bindings given with --bind: one whose Yoink! does not take what
// this program writes is a problem; one without Yoink! yet, as a target before its provision, is none.
func (e *Env) compatProblems(ctx context.Context, b *switchover.Bundle, binds map[string]string) []string {
	var problems []string
	for _, name := range []string{b.Plan.Spec.Source.APIBinding, b.Plan.Spec.Target.APIBinding} {
		dir, ok := binds[name]
		if name == "" || !ok {
			continue
		}
		keys, err := switchover.ReadKeys(dir)
		if err == nil {
			_, err = switchover.KubernetesCompat{Version: e.Version}.Check(ctx, keys, false)
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("the cluster of %s: %v", name, err))
		}
	}
	return problems
}

func (e *Env) switchoverStatus(args []string) error {
	fs := flagset.New("switchover status", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	in := fs.String("in", "", "the run's directory")
	asJSON := fs.Bool("json", false, "print the journal as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *in == "" {
		return usageError{errors.New("switchover status needs --in <run directory>")}
	}
	j, err := switchover.ReadJournal(*in)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(e.Out)
		enc.SetIndent("", " ")
		return enc.Encode(j)
	}
	fmt.Fprintf(e.Out, "run %s of %s (%s): %s -> %s, %s\n", j.ID, j.Plan.Name, j.Mode, j.Source.Cluster, j.Target.Cluster, j.Outcome)
	if a := j.Abandonment; a != nil {
		fmt.Fprintf(e.Out, "abandoned by %s at %s\n", a.By, a.At.Format(time.RFC3339))
		if len(a.LeftEffects) > 0 {
			fmt.Fprintf(e.Out, "effects left without their undo: %s\n", strings.Join(a.LeftEffects, ", "))
		}
	}
	for _, b := range j.Builds {
		fmt.Fprintf(e.Out, "build %s from %s\n", b.Build, b.From.Format(time.RFC3339))
	}
	for _, a := range j.Attempts {
		undone := "its undo incomplete"
		if a.Undone {
			undone = "undone"
		}
		fmt.Fprintf(e.Out, "attempt %d: %s, closed %s, %s\n", a.Attempt, a.Outcome, a.Closed.Format(time.RFC3339), undone)
	}
	if j.Attempt > 1 {
		fmt.Fprintf(e.Out, "attempt %d:\n", j.Attempt)
	}
	for _, p := range j.Phases {
		fmt.Fprintf(e.Out, "%s: %s\n", p.Name, p.State)
		for _, s := range p.Steps {
			line := fmt.Sprintf("  %-28s %s", s.Name, s.State)
			if s.Error != "" {
				line += ": " + s.Error
			}
			if s.Reason != "" {
				line += ", " + s.Message
			}
			if s.EarlierPlan != "" {
				line += ", under the earlier plan " + s.EarlierPlan
			}
			fmt.Fprintln(e.Out, line)
		}
	}
	return nil
}

// terminal asks the person at the workstation, unless --confirm gave the phrase ahead.
type terminal struct {
	in    *bufio.Reader
	out   io.Writer
	given map[string]string
	who   string
}

func (t *terminal) Confirm(ctx context.Context, ref, message string, show []string, phrase string) (string, error) {
	if given, ok := t.given[ref]; ok {
		if given != phrase {
			return "", fmt.Errorf("the confirmation given for %s is not its phrase", ref)
		}
		return t.who + " (--confirm)", nil
	}
	fmt.Fprintf(t.out, "\n%s\n%s\n", ref, message)
	for _, line := range show {
		fmt.Fprintf(t.out, "  %s\n", line)
	}
	fmt.Fprintf(t.out, "Type %s to confirm: ", phrase)
	type read struct {
		line string
		err  error
	}
	answer := make(chan read, 1)
	go func() {
		line, err := t.in.ReadString('\n')
		answer <- read{line, err}
	}()
	var line string
	select {
	case <-ctx.Done():
		// Ctrl-C or SIGTERM at the prompt: the run is interrupted there and asks again when it resumes
		fmt.Fprintln(t.out)
		return "", ctx.Err()
	case got := <-answer:
		if got.err != nil && got.line == "" {
			return "", fmt.Errorf("%s waits for a confirmation: %w", ref, got.err)
		}
		line = got.line
	}
	if strings.TrimSpace(line) != phrase {
		return "", fmt.Errorf("%s was not confirmed", ref)
	}
	return t.who, nil
}

// newestObjectsPoint fetches the newest point of the plan's objects' data set into a temporary directory, as a
// new run's early check does (CheckObjects), with the plan's repositories, the workstation's credential from the
// environment and keys: the point switchover plan classifies when --point gives none. Empty for a plan whose
// object restore takes no newest point. done removes what it fetched.
func (e *Env) newestObjectsPoint(ctx context.Context, b *switchover.Bundle, keys decryptKeys) (point string, done func(), err error) {
	done = func() {}
	plan := b.Plan
	dataSet, ok := newestObjectsChecked(plan)
	if !ok {
		return "", done, nil
	}
	dir, err := os.MkdirTemp("", "yoink-plan-point-")
	if err != nil {
		return "", done, err
	}
	done = func() { os.RemoveAll(dir) }
	// the fetch's own lines go to the error output, so that the report alone is the output (--json)
	quiet := *e
	quiet.Out = e.Err
	steps := &SwitchoverSteps{Env: &quiet, Identity: keys.identity, Master: keys.master, Stores: StoreArgs(plan.Spec.Repositories)}
	if point, err = steps.fetchOf(ctx, plan.Spec.Source.Cluster, dataSet, "", filepath.Join(dir, "point")); err != nil {
		return "", done, fmt.Errorf("the newest point of %s (give --point <point>.tar, or --point none to classify none): %w", dataSet, err)
	}
	return point, done, nil
}

// classify runs the plan's objects' check on the point with the plan's object settings, as a procedure step of the
// run would, and returns its report.
func (e *Env) classify(b *switchover.Bundle, point, catalog, worker, engine string) (map[string]any, error) {
	dir, err := os.MkdirTemp("", "yoink-classify-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cli, err := NewEngine(engine)
	if err != nil {
		return nil, err
	}
	program, err := e.stepProgram(runtime.GOOS, worker, nil, dir)
	if err != nil {
		return nil, err
	}
	defer program.close()
	var current *replay.Declarations
	if catalog != "" {
		raw, err := os.ReadFile(catalog)
		if err != nil {
			return nil, err
		}
		if current, err = replay.ParseDeclarations(raw, time.Now()); err != nil {
			return nil, err
		}
	}
	return classifyPoint(context.Background(), b, point, dir, program.path, current, cli, e.Err)
}

// classifyPoint runs the plan's objects' check, an extra action of the point's procedure, in dir with the plan's
// object settings and returns its report.
func classifyPoint(ctx context.Context, b *switchover.Bundle, point, dir, program string, current *replay.Declarations, cli replay.Engine, out io.Writer) (map[string]any, error) {
	objects := b.Plan.Spec.Objects
	if objects == nil || objects.Check == nil {
		return nil, errors.New("the plan's objects declare no check")
	}
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	set, err := objectSettings(b, work, "")
	if err != nil {
		return nil, err
	}
	o := replay.Options{Point: point, Parent: dir, Work: work, Worker: program, Action: objects.Check.Action, Set: set, Keep: true, Engine: cli, Current: current, Out: out, Err: out, StepTimeout: time.Hour}
	report, err := replay.Replay(ctx, o)
	if err != nil {
		return nil, err
	}
	if !replay.Passed(report.Outcome) {
		return nil, errors.New(report.Message)
	}
	raw, err := os.ReadFile(filepath.Join(work, objects.Check.Report))
	if err != nil {
		return nil, err
	}
	var c map[string]any
	return c, json.Unmarshal(raw, &c)
}

func cmpReader(r io.Reader) io.Reader {
	if r == nil {
		return strings.NewReader("")
	}
	return r
}
