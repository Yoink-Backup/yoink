package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/report"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// readerService is the age reader's Service as the chart installs it in the release namespace yoink-system.
const readerService = "yoink-system/backup-reader:9090"

// Report runs yoink report, of a program of version: the audit report (package report) on stdout. It exits with the
// report's verdict, or with ExitFailed when no report could be made.
func Report(ctx context.Context, args []string, out, errOut io.Writer, connect Connect, program string) int {
	fs := flagset.New("report", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "the cluster")
	kubeconfig := fs.String("kubeconfig", "", kubeconfigHelp)
	kubeContext := fs.String("context", "", "kubeconfig context")
	format := formatFlag(fs, formatText, formatJSON, formatMarkdown)
	reader := fs.String("reader", readerService, "the age reader's Service, <namespace>/<service>:<port>, read through the API server's service proxy")
	copyBudget := fs.Duration("copy-budget", 0, "how long one copier write after capture may take (the chart's copier.copyBudgetSeconds; default: what the age reader says, else 2h30m)")
	var namespace string
	fs.Func("namespace", "limit the report to one Kubernetes namespace", func(value string) error {
		if !statusview.ValidNamespace(value) {
			return errors.New("expected a Kubernetes namespace")
		}
		namespace = value
		return nil
	})
	if code, done := parse(fs, args, out, errOut); done {
		return code
	}
	readerNamespace, service, _ := strings.Cut(*reader, "/")
	service, port, _ := strings.Cut(service, ":")
	switch {
	case *cluster == "":
		return misuse(errOut, fs.Name(), errNoCluster)
	case fs.NArg() != 0:
		return misuse(errOut, fs.Name(), fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	case readerNamespace == "" || service == "" || port == "":
		return misuse(errOut, fs.Name(), fmt.Errorf("--reader %q is no <namespace>/<service>:<port>", *reader))
	case *copyBudget < 0:
		return misuse(errOut, fs.Name(), errors.New("--copy-budget must not be negative"))
	}
	env, err := connect(ctx, *cluster, *kubeconfig, *kubeContext)
	if err != nil {
		return fail(errOut, err)
	}
	findings := func(ctx context.Context) (api.Findings, error) {
		var f api.Findings
		data, err := env.Core.CoreV1().Services(readerNamespace).ProxyGet("http", service, port, api.FindingsPath, nil).DoRaw(ctx)
		if err != nil {
			return f, err
		}
		return f, json.Unmarshal(data, &f)
	}
	facts, err := report.Gather(ctx, env.Dyn, findings, *cluster, namespace)
	if err != nil {
		return fail(errOut, err)
	}
	facts.CopyBudget = *copyBudget
	result := report.Evaluate(facts, env.Now(), program)
	switch chosenFormat(*format, out) {
	case formatMarkdown:
		_, err = io.WriteString(out, result.Markdown())
	case formatText:
		_, err = io.WriteString(out, reportText(result, terminal.For(out)))
	default:
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(result)
	}
	if err != nil {
		return fail(errOut, err)
	}
	return result.ExitCode()
}
