// Package cli holds yoink's commands against a cluster with the person's own kubeconfig; cmd/yoink keeps version and help.
package cli

import (
	"context"
	"encoding/json"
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
	"github.com/Yoink-Backup/yoink/internal/online"
	"github.com/Yoink-Backup/yoink/internal/shell"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// Usage lists the commands against a cluster, for cmd/yoink's usage text.
const Usage = `  preview-enrollment --cluster <cluster> [--policy <file>]   evaluate registration against live resource metadata
  status --cluster <cluster> [--namespace <namespace>]  registered DataSets and retained Restores as JSON, including procedure enrollment
  report --cluster <cluster> [--namespace <namespace>] [--format json|markdown]
                                                   audit report on every registered data set's protection, control by
                                                   control; it exits 0 when all hold, 3 when one does not, 4 when data
                                                   is insufficient
  backup <namespace>/<data set> --cluster <cluster> [--reason <why>]
                                                   start the data set's backup now: a Backup of the procedure-bound data set
  test   <namespace>/<data set> --cluster <cluster> [--reason <why>]
                                                   start the data set's restore test now, of its newest sealed point
  restore <namespace>/<data set> --cluster <cluster> --mode drill|beside|recover [--point <sealed-id>] --request-name <name> [--reason <why>]
                                                   submit a named procedure restore at the exact recovery point; mode drill
                                                   without --point tests the newest sealed point, beside needs --reason;
                                                   recover overwrites the live store with the point: it prints what it
                                                   overwrites and loses, and runs only with --confirm <namespace>/<data set>
                                                   (--skip-final-point takes no final point of the store first)
  preserve <namespace>/<data set> --cluster <cluster> --point <sealed-id> --reason <why> [--class <name>]
                                                   keep one recovery point beyond its retention: a second, complete copy,
                                                   locked for the preservation class's days; it prints the size and the end
                                                   date and runs only with --confirm <namespace>/<data set>, since it cannot
                                                   be undone; put no personal data or secrets in the reason (--another
                                                   makes one more copy of a point preserved in the class already)
  stop   <namespace>/<run> --cluster <cluster> [--reason <why>]
                                                   stop a running Backup or procedure Restore: the platform ends its
                                                   running step, removes what it made and records you as its stopper

  <why> is your reason in your words, which the run shows to everyone who may read it; a restore beside or a recover
  needs one. Run a
  command with -h for its options.`

const kubeconfigHelp = "kubeconfig (default: $YOINK_KUBE_DIR/<cluster>.yaml, else $KUBECONFIG or ~/.kube/config with the context $YOINK_KUBE_CONTEXT names with {cluster} replaced, else the context <cluster>)"

// Commands are the names of the commands against a cluster.
var Commands = []string{"status", "backup", "test", "restore", "preserve", "stop", "preview-enrollment"}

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
	fs := flagset.New("yoink "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	cluster := fs.String("cluster", "", "the cluster")
	kubeconfig := fs.String("kubeconfig", "", kubeconfigHelp)
	kubeContext := fs.String("context", "", "kubeconfig context")
	var namespace string
	var mode, point, requestName, reason, confirm string
	var skipFinalPoint, another bool
	var class string
	if command != "status" {
		fs.StringVar(&reason, "reason", "", "why you ask, in your words (up to 1024 characters); a restore beside needs one")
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
	if command == "status" {
		fs.Func("namespace", "limit the status to one Kubernetes namespace", func(value string) error {
			if !statusview.ValidNamespace(value) {
				return errors.New("expected a Kubernetes namespace")
			}
			namespace = value
			return nil
		})
	}
	fs.Usage = func() {
		fmt.Fprintf(errOut, "usage: yoink %s --cluster <cluster> [options]\n\n%s\n\noptions:\n", command, Usage)
		fs.PrintDefaults()
	}
	target, rest := positional(args[1:], "skip-final-point", "another")
	if err := fs.Parse(rest); err != nil {
		return ExitUsage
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
			fmt.Fprintln(errOut, "yoink status applies to the cluster and takes no data set")
			return ExitUsage
		}
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(errOut, "yoink %s takes one <namespace>/<data set>, --cluster, --kubeconfig and --context only\n", command)
		return ExitUsage
	}
	return platform(ctx, command, target, reason, *cluster, *kubeconfig, *kubeContext, namespace, out, errOut, connect)
}

// platform runs the backup platform's commands against a cluster (internal/online).
func platform(ctx context.Context, command, target, reason, cluster, kubeconfig, kubeContext, namespace string, out, errOut io.Writer, connect Connect) int {
	if cluster == "" || (command != "status" && target == "") {
		fmt.Fprintf(errOut, "usage: yoink %s <namespace>/<data set> --cluster <cluster>\n\n%s\n", command, Usage)
		return ExitUsage
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	if command == "status" {
		var view statusview.Status
		view, err = statusview.ReadStatus(ctx, env.Dyn, cluster, namespace)
		if err == nil {
			err = json.NewEncoder(out).Encode(view)
		}
	} else {
		kind := map[string]string{"backup": "backup", "test": "restore-test"}[command]
		o := &online.Env{Dyn: env.Dyn, Now: env.Now}
		var started online.Started
		if started, err = o.StartRun(ctx, target, kind, reason); err == nil {
			ns := strings.SplitN(target, "/", 2)[0]
			fmt.Fprintf(out, "started %s %s/%s; stop it with yoink stop %s/%s --cluster %s\n", started.Kind, ns, started.Name, ns, started.Name, cluster)
		}
	}
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	return ExitOK
}

// preserveCommand asks to keep a recovery point beyond its retention, once the person confirmed what that costs by
// naming the data set.
func preserveCommand(ctx context.Context, fs *flag.FlagSet, req online.PreserveRequest, confirm, cluster, kubeconfig, kubeContext string, connect Connect, out, errOut io.Writer) int {
	err := req.Validate()
	if err == nil && (fs.NArg() != 0 || cluster == "") {
		err = errors.New("yoink preserve takes one <namespace>/<data set> and --cluster")
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return ExitUsage
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	plan, err := online.PlanPreserve(ctx, env.Dyn, req, env.Now())
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	fmt.Fprint(out, plan.Text())
	dataSet := req.Namespace + "/" + req.DataSet
	if confirm != dataSet {
		fmt.Fprintf(out, "Nothing was requested. To preserve, run the command again with --confirm %s\n", dataSet)
		return ExitUsage
	}
	name, uid, err := plan.Create(ctx, env.Dyn)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	fmt.Fprintf(out, "Preservation %s/%s requested. It is kept only once its phase is Preserved: kubectl%s -n %s get preservation %s\n",
		req.Namespace, name, env.connectionFlags, req.Namespace, name)
	fmt.Fprintf(out, "Without the cluster, it restores with yoink --offline restore %s --preserved %s\n", dataSet, uid)
	return ExitOK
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
		fmt.Fprintln(errOut, "usage: yoink stop <namespace>/<run> --cluster <cluster> [--reason <why>], with optional --kubeconfig and --context")
		return ExitUsage
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	kind, err := online.StopRun(ctx, env.Dyn, namespace, run, reason)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
	}
	fmt.Fprintf(out, "asked the platform to stop %s %s/%s; it ends the running step at its next pass\n", kind, namespace, run)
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
		fmt.Fprintln(errOut, "a point restore takes a DataSet, --cluster, --request-name, --mode drill|beside|recover and --point (a restore test may leave it out for the newest sealed point), with optional --reason, --kubeconfig and --context; a recover also takes --confirm and --skip-final-point")
		return ExitUsage
	}
	if err := req.Validate(); err != nil {
		fmt.Fprintln(errOut, err)
		return ExitUsage
	}
	env, err := connect(ctx, cluster, kubeconfig, kubeContext)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return ExitFailed
	}
	if req.Mode == api.ModeRecover {
		plan, err := online.PlanRecover(ctx, env.Core, env.Dyn, req.Namespace, req.DataSet, req.Point, !req.SkipFinalPoint)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return ExitFailed
		}
		return recoverRestore(ctx, env, req, plan, confirm, cluster, out, errOut)
	}
	name, err := req.Create(ctx, env.Dyn)
	if err != nil {
		fmt.Fprintln(errOut, err)
		return ExitFailed
	}
	fmt.Fprintf(out, "Restore %s/%s requested at recovery point %s\n", req.Namespace, name, req.Point)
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
	fmt.Fprint(out, plan.Text())
	if confirm != plan.DataSet {
		fmt.Fprintf(out, "Nothing was requested. To recover, run the command again with --confirm %s\n", plan.DataSet)
		return ExitUsage
	}
	restores := env.Dyn.Resource(api.Restores).Namespace(req.Namespace)
	if _, err := restores.Get(ctx, req.Name, metav1.GetOptions{}); err == nil {
		fmt.Fprintf(out, "Restore %s/%s exists already; waiting for its end\n", req.Namespace, req.Name)
	} else if !apierrors.IsNotFound(err) {
		fmt.Fprintln(errOut, err)
		return ExitFailed
	} else {
		if len(plan.Running) > 0 {
			if err := online.StopWorkloads(ctx, env.Core, req.Namespace, plan.Running, stopTimeout); err != nil {
				fmt.Fprintln(errOut, err)
				fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, plan.Running))
				return ExitFailed
			}
			fmt.Fprintf(out, "stopped %s\n", workloadNames(plan.Running))
		}
		req.Stopped = plan.Running
		if _, createErr := req.Create(ctx, env.Dyn); createErr != nil {
			fmt.Fprintln(errOut, createErr)
			if apierrors.IsInvalid(createErr) || apierrors.IsForbidden(createErr) || apierrors.IsUnauthorized(createErr) || apierrors.IsBadRequest(createErr) {
				// The API rejected the request before it was stored.
				if err := online.StartWorkloads(ctx, env.Core, req.Namespace, plan.Running); err != nil {
					fmt.Fprintln(errOut, err)
					fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, plan.Running))
				}
				return ExitFailed
			}
			// A lost response can leave the coordinator writing into the subject.
			if _, err := restores.Get(ctx, req.Name, metav1.GetOptions{}); err != nil {
				fmt.Fprintf(errOut, "Could not confirm whether Restore %s/%s was created: %v. Check the Restore and retry with the same --request-name. Keep writers stopped while its outcome is unknown.\n", req.Namespace, req.Name, err)
				if len(plan.Running) > 0 {
					fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, plan.Running))
				}
				return ExitFailed
			}
		}
		fmt.Fprintf(out, "Restore %s/%s requested at recovery point %s\n", req.Namespace, req.Name, req.Point)
	}
	end, err := req.WaitRestore(ctx, env.Dyn, func(message string) { fmt.Fprintln(out, "  "+message) })
	if err != nil {
		fmt.Fprintln(errOut, err)
		return ExitFailed
	}
	if end.Phase == api.Succeeded {
		if err := online.StartWorkloads(ctx, env.Core, req.Namespace, end.Stopped); err != nil {
			fmt.Fprintln(errOut, err)
			fmt.Fprint(errOut, startCommands(env, cluster, req.Namespace, end.Stopped))
			return ExitFailed
		}
		if len(end.Stopped) > 0 {
			fmt.Fprintf(out, "started %s again\n", workloadNames(end.Stopped))
		}
		fmt.Fprintf(out, "Recovered: %s\n", end.Message)
		return ExitOK
	}
	fmt.Fprintf(errOut, "The recover %s: %s\n", strings.ToLower(end.Phase), end.Message)
	if len(end.Stopped) > 0 {
		fmt.Fprintf(errOut, "%s stay stopped: the store may hold a partial restore, and nothing starts writing onto it by itself.\n", workloadNames(end.Stopped))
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
	for _, w := range workloads {
		fmt.Fprintf(&b, "  kubectl%s -n %s scale %s/%s --replicas=%d\n", flags, namespace, strings.ToLower(w.Kind), w.Name, w.Replicas)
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
