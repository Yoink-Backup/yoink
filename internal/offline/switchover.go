package offline

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/user"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// switchoverCommand runs one switchover command (internal/switchover): plan, run, status or rollback.
func (e *Env) switchoverCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageError{errors.New("switchover needs a command: plan, run, status or rollback")}
	}
	switch args[0] {
	case "plan":
		return e.switchoverPlan(args[1:])
	case "run", "rollback":
		return e.switchoverRun(ctx, args[0], args[1:])
	case "status":
		return e.switchoverStatus(args[1:])
	}
	return usageError{fmt.Errorf("switchover has no command %q", args[0])}
}

func (e *Env) switchoverPlan(args []string) error {
	fs := flagset.New("switchover plan", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var plans stringList
	fs.Var(&plans, "plan", "a file of the plan, its actions, runtimes and binding formats (YAML or JSON; repeatable)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || len(plans) == 0 {
		return usageError{errors.New("switchover plan needs --plan <file> (repeatable)")}
	}
	b, err := switchover.Load(plans)
	if err != nil {
		return err
	}
	r := switchover.Report(b)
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
	until := fs.String("until", "", "the last phase to run (provision, restore, precheck, freeze, activate or verify)")
	binds, confirms, resolves := pairs{}, pairs{}, pairs{}
	fs.Var(binds, "bind", "<binding>=<directory of key files>: a binding of the plan (repeatable)")
	fs.Var(confirms, "confirm", "<phase>.<step>=<phrase>: a confirmation given ahead, for a run another tool drives (repeatable)")
	fs.Var(resolves, "resolve", "<phase>.<step>=done|redo: whether an interrupted step that cannot tell took effect (repeatable)")
	fs.Var(&bundles, "bundle", "an OCI layout of the recovery bundle, tried before any registry (repeatable, in order)")
	engine := fs.String("engine", "", "podman or docker; by default podman, else docker, on PATH")
	accept := fs.Bool("accept-plan-change", false, "take a plan that changed in phases the run has not started")
	leaseNamespace := fs.String("lease-namespace", "kube-system", "the namespace of the Lease that holds each cluster for the run; empty takes none")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || len(plans) == 0 || *in == "" {
		return usageError{fmt.Errorf("switchover %s needs --plan <file> and --in <private directory>", command)}
	}
	b, err := switchover.Load(plans)
	if err != nil {
		return err
	}
	if problems := switchover.Validate(b); len(problems) > 0 {
		return fmt.Errorf("the plan cannot run (switchover plan shows why): %s", strings.Join(problems, "; "))
	}
	cli, err := NewEngine(*engine)
	if err != nil {
		return err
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
		Bundle: b, Dir: *in, Until: *until, Bind: binds, Engine: cli, Bundles: bundles, Out: e.Out, Err: e.Err,
		Confirm: &terminal{in: bufio.NewReader(e.In), out: e.Err, given: confirms, who: who}, Person: who, Now: now,
		Resolve: resolves, AcceptPlanChange: *accept,
	}
	if *leaseNamespace != "" {
		o.Leases = switchover.KubernetesLease{Namespace: *leaseNamespace, Now: now}
	}
	run, err := switchover.Open(o)
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "run %s of the plan %s in %s\n", run.Journal.ID, b.Plan.Name, *in)
	if command == "rollback" {
		err = run.Rollback(ctx)
	} else {
		err = run.Run(ctx)
	}
	fmt.Fprintf(e.Out, "run %s: %s\n", run.Journal.ID, run.Journal.Outcome)
	return err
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
	for _, p := range j.Phases {
		fmt.Fprintf(e.Out, "%s: %s\n", p.Name, p.State)
		for _, s := range p.Steps {
			line := fmt.Sprintf("  %-28s %s", s.Name, s.State)
			if s.Error != "" {
				line += ": " + s.Error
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

func (t *terminal) Confirm(ref, message string, show []string, phrase string) (string, error) {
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
	line, err := t.in.ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("%s waits for a confirmation: %w", ref, err)
	}
	if strings.TrimSpace(line) != phrase {
		return "", fmt.Errorf("%s was not confirmed", ref)
	}
	return t.who, nil
}
