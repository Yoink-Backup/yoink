package serve

import (
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// runTofuState runs one step of the tofu-state procedure inside a procedure step's container (the platform installs
// this program there): capture writes the archive of a GitLab project's OpenTofu states to standard output, read with
// the binding's GITLAB_TOKEN; load-sql and verify-sql read that archive from standard input, check it against its index
// and write the psql script that loads the states into OpenTofu's pg backend schema or checks them there.
func runTofuState(ctx context.Context, args []string, in io.Reader, out io.Writer, getenv func(string) string) error {
	if len(args) == 0 {
		return errors.New("tofu-state requires capture, load-sql or verify-sql")
	}
	fs := flagset.New("tofu-state "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "capture":
		var source api.Source
		fs.StringVar(&source.URL, "url", "", "GitLab's address")
		fs.StringVar(&source.Project, "project", "", "the project whose states it captures")
		fs.StringVar(&source.Exclude, "exclude", "", "an expression of the state names it leaves out")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 || source.URL == "" || source.Project == "" {
			return errors.New("tofu-state capture requires --url and --project")
		}
		_, err := worker.CaptureStates(ctx, out, source, getenv("GITLAB_TOKEN"), &http.Client{Timeout: 5 * time.Minute}, time.Now())
		return err
	case "load-sql", "verify-sql":
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return errors.New("tofu-state " + args[0] + " takes no arguments: the archive comes on standard input")
		}
		script := worker.StatesLoadSQL
		if args[0] == "verify-sql" {
			script = worker.StatesVerifySQL
		}
		_, err := script(in, out)
		return err
	}
	return errors.New("tofu-state requires capture, load-sql or verify-sql")
}

// tofuState is the command's frame: the process's standard streams and environment.
func tofuState(ctx context.Context, args []string) error {
	return runTofuState(ctx, args, os.Stdin, os.Stdout, os.Getenv)
}
