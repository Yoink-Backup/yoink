// Package cli holds yoink's commands against a cluster with the person's own kubeconfig; cmd/yoink keeps version and help.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/help"
	"github.com/Yoink-Backup/yoink/internal/online"
	"github.com/Yoink-Backup/yoink/internal/shell"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

const kubeconfigHelp = "kubeconfig (default: $YOINK_KUBE_DIR/<cluster>.yaml, else $KUBECONFIG or ~/.kube/config with the context $YOINK_KUBE_CONTEXT names with {cluster} replaced, else the context <cluster>)"

// Commands are the names of the commands against a cluster.
var Commands = []string{"status", "backup", "test", "restore", "preserve", "stop", "preview-enrollment"}

var errNoCluster = errors.New("name the cluster with --cluster")

// Exit codes.
const (
	ExitOK     = 0
	ExitFailed = 1
	ExitUsage  = 2
)

// Connection is a cluster reached with the person's own kubeconfig: the clients the commands use, the clock and the
// connection flags for commands the operator runs against the same cluster.
type Connection struct {
	Core kubernetes.Interface
	Dyn  dynamic.Interface
	Meta metadata.Interface // resources by their metadata only, for the enrollment preview
	Now  func() time.Time
	// connectionFlags selects this connection in the commands printed for the operator.
	connectionFlags string
}

// Connect connects to a cluster; tests replace it.
type Connect func(ctx context.Context, cluster, kubeconfig, kubeContext string) (*Connection, error)

// Main runs one command (args[0] is its name) of a program of version and returns its exit code.
func Main(ctx context.Context, args []string, out, errOut io.Writer, connect Connect) int {
	command := args[0]
	if command == "preview-enrollment" {
		return previewEnrollment(ctx, args[1:], out, errOut, connect)
	}
	fs := flagset.New(command, flag.ContinueOnError)
	cluster := fs.String("cluster", "", "the cluster")
	kubeconfig := fs.String("kubeconfig", "", kubeconfigHelp)
	kubeContext := fs.String("context", "", "kubeconfig context")
	var namespace string
	var mode, point, requestName, reason, confirm string
	var skipFinalPoint, another bool
	var class string
	if command != "status" {
		fs.StringVar(&reason, "reason", "", reasonUsage(command))
	}
	if command == "restore" {
		fs.StringVar(&mode, "mode", "", "drill, beside or recover")
		fs.StringVar(&confirm, "confirm", "", "a recover's: the <namespace>/<data set> it overwrites, once you read what it loses")
		fs.BoolVar(&skipFinalPoint, "skip-final-point", false, "a recover's: take no final point of the store before it is overwritten")
		fs.StringVar(&point, "point", "", "immutable recovery point ID for a procedure restore")
		fs.StringVar(&requestName, "request-name", "", "Kubernetes name for this restore attempt; reuse it when retrying")
	}
	if command == "preserve" {
		fs.StringVar(&point, "point", "", "the recovery point's ID")
		fs.StringVar(&class, "class", "", "the preservation class of the point's plan (default: the only one)")
		fs.StringVar(&confirm, "confirm", "", "the <namespace>/<data set> preserved, once you read what it costs")
		fs.BoolVar(&another, "another", false, "make one more full copy of a point preserved in the class already")
	}
	var format *string
	if command == "status" {
		format = formatFlag(fs, formatText, formatJSON)
		fs.Func("namespace", "limit the status to one Kubernetes namespace", func(value string) error {
			if !statusview.ValidNamespace(value) {
				return errors.New("expected a Kubernetes namespace")
			}
			namespace = value
			return nil
		})
	}
	target, rest := positional(args[1:], "skip-final-point", "another")
	if code, done := parse(fs, rest, out, errOut); done {
		return code
	}
	switch command {
	case "preserve":
		namespace, dataSet, _ := strings.Cut(target, "/")
		req := online.PreserveRequest{Namespace: namespace, DataSet: dataSet, Point: point, Class: class, Reason: reason, Another: another}
		return preserveCommand(ctx, fs, req, confirm, *cluster, *kubeconfig, *kubeContext, connect, out, errOut)
	case "stop":
		return stopCommand(ctx, fs, target, reason, *cluster, *kubeconfig, *kubeContext, connect, out, errOut)
	case "restore":
		namespace, dataSet, _ := strings.Cut(target, "/")
		req := online.PointRequest{Namespace: namespace, DataSet: dataSet, Name: requestName, Point: point, Mode: mode, Reason: reason, SkipFinalPoint: skipFinalPoint}
		return pointRestore(ctx, fs, req, confirm, *cluster, *kubeconfig, *kubeContext, connect, out, errOut)
	case "status":
		if target != "" {
			return misuse(errOut, command, errors.New("status applies to the cluster and takes no data set"))
		}
	}
	if fs.NArg() > 0 {
		return misuse(errOut, command, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if command == "status" {
		return status(ctx, *cluster, *kubeconfig, *kubeContext, namespace, *format, out, errOut, connect)
	}
	return start(ctx, command, target, reason, *cluster, *kubeconfig, *kubeContext, out, errOut, connect)
}

// reasonUsage describes a command's --reason.
func reasonUsage(command string) string {
	switch command {
	case "restore":
		return "why you ask, in your words (up to 1024 characters); a restore beside or a recover needs one"
	case "preserve":
		return "why you ask, in your words (up to 256 characters), without personal data or secrets"
	}
	return "why you ask, in your words (up to 1024 characters)"
}

// parse parses a command's flags. The command is done, with its exit code, when the person asked for its help or the
// arguments are wrong.
func parse(fs *flag.FlagSet, args []string, out, errOut io.Writer) (code int, done bool) {
	err := flagset.Parse(fs, args, out)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return ExitOK, true
	case err != nil:
		return misuse(errOut, fs.Name(), err), true
	}
	return ExitOK, false
}

// misuse reports a wrong command line.
func misuse(errOut io.Writer, command string, problem error) int {
	help.Misuse(errOut, command, problem)
	return ExitUsage
}

// fail reports why a command failed.
func fail(errOut io.Writer, err error) int {
	terminal.Fail(errOut, err)
	return ExitFailed
}

// start starts a data set's backup or restore test now.
func start(ctx context.Context, command, target, reason, cluster, kubeconfig, kubeContext string, out, errOut io.Writer, connect Connect) int {
	switch {
	case target == "":
		return misuse(errOut, command, errors.New("name the data set as <namespace>/<data set>"))
	case cluster == "":
		return misuse(errOut, command, errNoCluster)
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	kind := map[string]string{"backup": "backup", "test": "restore-test"}[command]
	started, err := (&online.Env{Dyn: env.Dyn, Now: env.Now}).StartRun(ctx, target, kind, reason)
	if err != nil {
		return fail(errOut, err)
	}
	run := strings.SplitN(target, "/", 2)[0] + "/" + started.Name
	terminal.Done(out, "started", " %s %s", started.Kind, run)
	terminal.Next(out, "To stop it:", "yoink stop "+run+" --cluster "+shell.Word(cluster)+env.connectionFlags)
	return ExitOK
}

// preserveCommand asks to keep a recovery point beyond its retention, once the person confirmed what that costs by
// naming the data set.
func preserveCommand(ctx context.Context, fs *flag.FlagSet, req online.PreserveRequest, confirm, cluster, kubeconfig, kubeContext string, connect Connect, out, errOut io.Writer) int {
	err := req.Validate()
	if err == nil && (fs.NArg() != 0 || cluster == "") {
		err = errors.New("preserve takes one <namespace>/<data set> and --cluster")
	}
	if err != nil {
		return misuse(errOut, fs.Name(), err)
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	plan, err := online.PlanPreserve(ctx, env.Dyn, req, env.Now())
	if err != nil {
		return fail(errOut, err)
	}
	printPlan(out, plan.Text())
	dataSet := req.Namespace + "/" + req.DataSet
	if confirm != dataSet {
		notConfirmed(out, "preserve", dataSet)
		return ExitUsage
	}
	name, uid, err := plan.Create(ctx, env.Dyn)
	if err != nil {
		return fail(errOut, err)
	}
	terminal.Done(out, "requested", " Preservation %s/%s; the point is kept only once its phase is Preserved", req.Namespace, name)
	terminal.Next(out, "To read its phase:", fmt.Sprintf("kubectl%s -n %s get preservation %s", env.connectionFlags, req.Namespace, name))
	terminal.Next(out, "To restore it without the cluster:", fmt.Sprintf("yoink --offline restore %s --preserved %s", dataSet, uid))
	return ExitOK
}

// printPlan shows what a command does once the person confirms it, its first line as the warning it is.
func printPlan(out io.Writer, text string) {
	first, rest, _ := strings.Cut(text, "\n")
	terminal.Prose(out, terminal.Caution, first+"\n")
	terminal.Prose(out, terminal.Plain, rest)
}

// notConfirmed says that a plan was only shown, and what confirms it.
func notConfirmed(out io.Writer, what, dataSet string) {
	fmt.Fprintf(out, "\n%s To %s, run the command again with %s\n", terminal.For(out).Paint(terminal.Heading, "Nothing was requested."),
		what, terminal.For(out).Paint(terminal.Command, "--confirm "+dataSet))
}

// stopCommand stops a running Backup or procedure Restore with the person's sign-in (online.StopRun).
func stopCommand(ctx context.Context, fs *flag.FlagSet, target, reason, cluster, kubeconfig, kubeContext string, connect Connect, out, errOut io.Writer) int {
	var invalid string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "cluster", "context", "kubeconfig", "reason":
		default:
			invalid = f.Name
		}
	})
	namespace, run, ok := strings.Cut(target, "/")
	if invalid != "" || fs.NArg() != 0 || cluster == "" || !ok || namespace == "" || run == "" {
		return misuse(errOut, fs.Name(), errors.New("stop takes one <namespace>/<run> and --cluster"))
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	kind, err := online.StopRun(ctx, env.Dyn, namespace, run, reason)
	if err != nil {
		return fail(errOut, err)
	}
	terminal.Done(out, "asked", " the platform to stop %s %s/%s; it ends the running step at its next pass", kind, namespace, run)
	return ExitOK
}

func pointRestore(ctx context.Context, fs *flag.FlagSet, req online.PointRequest, confirm, cluster, kubeconfig, kubeContext string, connect Connect, out, errOut io.Writer) int {
	var invalid string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "cluster", "context", "kubeconfig", "point", "request-name", "mode", "reason":
		case "confirm", "skip-final-point":
			if req.Mode != api.ModeRecover {
				invalid = f.Name
			}
		default:
			invalid = f.Name
		}
	})
	if invalid != "" || fs.NArg() != 0 || cluster == "" {
		problem := errors.New("restore takes one <namespace>/<data set>, --cluster, --request-name, --mode drill|beside|recover and --point, which a drill may leave out for the newest sealed point")
		if invalid != "" {
			problem = fmt.Errorf("--%s belongs to --mode recover only", invalid)
		}
		return misuse(errOut, fs.Name(), problem)
	}
	if err := req.Validate(); err != nil {
		return misuse(errOut, fs.Name(), err)
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	if req.Mode == api.ModeRecover {
		plan, err := online.PlanRecover(ctx, env.Core, env.Dyn, req.Namespace, req.DataSet, req.Point, !req.SkipFinalPoint)
		if err != nil {
			terminal.Fail(errOut, err)
			return ExitFailed
		}
		return recoverRestore(ctx, env, req, plan, confirm, cluster, out, errOut)
	}
	name, err := req.Create(ctx, env.Dyn)
	if err != nil {
		return fail(errOut, err)
	}
	terminal.Done(out, "requested", " Restore %s/%s at recovery point %s", req.Namespace, name, req.Point)
	return ExitOK
}

// positional takes the target (a data set or a run) out of the arguments, wherever it stands: every option but the
// switches takes a value, so an argument after an option without "=" is that option's value.
func positional(args []string, switches ...string) (string, []string) {
	var app string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			rest = append(rest, a)
			if !strings.Contains(a, "=") && !slices.Contains(switches, strings.TrimLeft(a, "-")) && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if app == "" {
			app = a
			continue
		}
		rest = append(rest, a)
	}
	return app, rest
}

// KubeconfigPath is the kubeconfig of a cluster when none is named: $YOINK_KUBE_DIR/<cluster>.yaml, if the directory is
// set and the file exists.
func KubeconfigPath(cluster string) string {
	dir := os.Getenv("YOINK_KUBE_DIR")
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, cluster+".yaml")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// DefaultContext is the kubeconfig context of a cluster when neither a kubeconfig nor a context is named: the pattern of
// $YOINK_KUBE_CONTEXT with {cluster} replaced by the cluster's name, else the cluster's name.
func DefaultContext(cluster string) string {
	pattern := os.Getenv("YOINK_KUBE_CONTEXT")
	if pattern == "" {
		return cluster
	}
	return strings.ReplaceAll(pattern, "{cluster}", cluster)
}

// Cluster connects to a cluster with the operator's own kubeconfig (the staff realm's sign-in, or a break-glass one),
// which must sign in: a person who cannot is told so before any command asks the cluster anything.
func Cluster(ctx context.Context, cluster, kubeconfig, kubeContext string) (*Connection, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	overrides := &clientcmd.ConfigOverrides{CurrentContext: kubeContext}
	switch {
	case kubeconfig != "":
		rules.ExplicitPath = kubeconfig
	case KubeconfigPath(cluster) != "":
		rules.ExplicitPath = KubeconfigPath(cluster)
	case kubeContext == "":
		overrides.CurrentContext = DefaultContext(cluster)
	}
	loaded := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	config, err := loaded.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig of cluster %s: %w", cluster, err)
	}
	// the commands this program tells a person to run reach the cluster the way it did
	flags := ""
	if rules.ExplicitPath != "" {
		flags += " --kubeconfig " + shell.Word(rules.ExplicitPath)
	}
	if name := overrides.CurrentContext; name != "" {
		flags += " --context " + shell.Word(name)
	} else if raw, err := loaded.RawConfig(); err == nil && raw.CurrentContext != "" {
		flags += " --context " + shell.Word(raw.CurrentContext)
	}
	config.UserAgent = "yoink"
	core, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	meta, err := metadata.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	if _, err := core.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("sign in to cluster %s: %w", cluster, err)
	}
	return &Connection{Core: core, Dyn: dyn, Meta: meta, Now: time.Now, connectionFlags: flags}, nil
}

// stopTimeout is how long a recover's command waits for the workloads it stopped to run no Pod.
const stopTimeout = 10 * time.Minute

// recoverRestore runs a recover as one command: once the person confirmed the plan by naming the data set, it stops the
// workloads the procedure names as stopped, as the person, requests the Restore, which keeps them, and waits for its
// end. A recover that passed starts them again; one that failed leaves them stopped, since the store may hold a
// partial restore, and says how to start them anyway or roll back to the final point. Run again with the same request
// name, it waits for that Restore instead of making another.
func recoverRestore(ctx context.Context, env *Connection, req online.PointRequest, plan online.RecoverPlan, confirm, cluster string, out, errOut io.Writer) int {
	printPlan(out, plan.Text())
	if confirm != plan.DataSet {
		notConfirmed(out, "recover", plan.DataSet)
		return ExitUsage
	}
	restores := env.Dyn.Resource(api.Restores).Namespace(req.Namespace)
	if _, err := restores.Get(ctx, req.Name, metav1.GetOptions{}); err == nil {
		fmt.Fprintf(out, "Restore %s/%s exists already; waiting for its end\n", req.Namespace, req.Name)
	} else if !apierrors.IsNotFound(err) {
		return fail(errOut, err)
	} else {
		err := req.Request(ctx, online.RecoverRequest{Core: env.Core, Dyn: env.Dyn, Running: plan.Running, Timeout: stopTimeout,
			Stopped:      func() { terminal.Done(out, "stopped", " %s", workloadNames(plan.Running)) },
			CreateFailed: func(err error) { terminal.Fail(errOut, err) },
		})
		if err != nil {
			requestFailed(errOut, env, cluster, req, plan.Running, err)
			return ExitFailed
		}
		terminal.Done(out, "requested", " Restore %s/%s at recovery point %s", req.Namespace, req.Name, req.Point)
	}
	end, err := req.WaitRestore(ctx, env.Dyn, func(message string) { fmt.Fprintln(out, "  "+message) })
	if err != nil {
		return fail(errOut, err)
	}
	if end.Phase == api.Succeeded {
		if err := online.StartWorkloads(ctx, env.Core, req.Namespace, end.Stopped); err != nil {
			terminal.Fail(errOut, err)
			fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, end.Stopped))
			return ExitFailed
		}
		if len(end.Stopped) > 0 {
			terminal.Done(out, "started", " %s again", workloadNames(end.Stopped))
		}
		terminal.Done(out, "Recovered:", " %s", end.Message)
		return ExitOK
	}
	terminal.Fail(errOut, fmt.Errorf("the recover %s: %s", strings.ToLower(end.Phase), end.Message))
	if len(end.Stopped) > 0 {
		terminal.Prose(errOut, terminal.Caution, workloadNames(end.Stopped)+" stay stopped: the store may hold a partial restore, and nothing starts writing onto it by itself.\n")
		fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, end.Stopped))
	}
	if end.FinalPoint != "" {
		fmt.Fprintf(errOut, "To roll back to the final point taken before the overwrite:\n  yoink restore %s --cluster %s --mode recover --point %s --request-name %s --reason %q --confirm %s%s\n",
			plan.DataSet, shell.Word(cluster), shell.Word(end.FinalPoint), rollbackName(req.Name), "roll back the failed recover "+req.Name, plan.DataSet, env.connectionFlags)
		if len(end.Stopped) > 0 {
			fmt.Fprintln(errOut, "  then start them as above once it passed.")
		}
	} else {
		fmt.Fprintln(errOut, "No final point was taken, so there is nothing to roll back to.")
	}
	return ExitFailed
}

// requestFailed says why a recover was not requested and what became of the workloads.
func requestFailed(errOut io.Writer, env *Connection, cluster string, req online.PointRequest, running []online.StoppedWorkload, err error) {
	var stopped online.StopError
	var rejected online.RejectedError
	var unknown online.UnknownError
	switch {
	case errors.As(err, &stopped):
		terminal.Fail(errOut, stopped.Err)
		fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, running))
	case errors.As(err, &rejected):
		terminal.Fail(errOut, rejected.Err)
		if rejected.Start != nil {
			terminal.Fail(errOut, rejected.Start)
			fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, running))
		}
	case errors.As(err, &unknown):
		terminal.Fail(errOut, unknown.Err)
		terminal.Prose(errOut, terminal.Caution, fmt.Sprintf("Could not confirm whether Restore %s/%s was created: %v. Check the Restore and retry with the same --request-name. Keep writers stopped while its outcome is unknown.\n", req.Namespace, req.Name, unknown.Check))
		if len(running) > 0 {
			fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, running))
		}
	default:
		terminal.Fail(errOut, err)
	}
}

// rollbackName is the request name of the recover that rolls back a failed one.
func rollbackName(name string) string {
	if len(name) > 244 {
		name = name[:244]
	}
	return name + "-rollback"
}

// startCommands are the kubectl commands that start stopped workloads with the replicas they ran with.
func startCommands(env *Connection, cluster, namespace string, workloads []online.StoppedWorkload) string {
	flags := env.connectionFlags
	if flags == "" {
		flags = " --context " + shell.Word(cluster)
	}
	var b strings.Builder
	b.WriteString("To start them anyway:\n")
	for _, command := range online.ScaleCommands("kubectl"+flags+" -n "+namespace, workloads) {
		fmt.Fprintf(&b, "  %s\n", command)
	}
	return b.String()
}

func workloadNames(workloads []online.StoppedWorkload) string {
	names := make([]string, len(workloads))
	for i, w := range workloads {
		names[i] = w.Kind + " " + w.Name
	}
	return strings.Join(names, ", ")
}
