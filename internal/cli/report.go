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
)

// readerService is the age reader's Service as the chart installs it in the release namespace yoink-system.
const readerService = "yoink-system/backup-reader:9090"

// Report runs yoink report, of a program of version: the audit report (package report) on stdout. It exits with the
// report's verdict, or with ExitFailed when no report could be made.
func Report(ctx context.Context, args []string, out, errOut io.Writer, connect Connect, program string) int {
	fs := flagset.New("yoink report", flag.ContinueOnError)
	fs.SetOutput(errOut)
	cluster := fs.String("cluster", "", "the cluster")
	kubeconfig := fs.String("kubeconfig", "", kubeconfigHelp)
	kubeContext := fs.String("context", "", "kubeconfig context")
	format := fs.String("format", "json", "json or markdown")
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
	fs.Usage = func() {
		fmt.Fprintf(errOut, "usage: yoink report --cluster <cluster> [options]\n\n%s\n\noptions:\n", Usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	readerNamespace, service, _ := strings.Cut(*reader, "/")
	service, port, _ := strings.Cut(service, ":")
	if *cluster == "" || fs.NArg() != 0 || (*format != "json" && *format != "markdown") || readerNamespace == "" || service == "" || port == "" || *copyBudget < 0 {
		fs.Usage()
		return ExitUsage
	}
	env, err := connect(ctx, *cluster, *kubeconfig, *kubeContext)
	if err != nil {
		fmt.Fprintf(errOut, "yoink: %v\n", err)
		return ExitFailed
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
		fmt.Fprintf(errOut, "yoink report: %v\n", err)
		return ExitFailed
	}
	facts.CopyBudget = *copyBudget
	result := report.Evaluate(facts, env.Now(), program)
	if *format == "markdown" {
		_, err = io.WriteString(out, result.Markdown())
	} else {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(result)
	}
	if err != nil {
		fmt.Fprintf(errOut, "yoink report: %v\n", err)
		return ExitFailed
	}
	return result.ExitCode()
}
