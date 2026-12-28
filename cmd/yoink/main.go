// yoink is a backup platform for Kubernetes: the one program that backs up, copies, tests and restores a cluster's data. It
// is a single static binary that runs on an operator's
// workstation (Linux, macOS, Windows) and in an image of the same build, and it needs nothing the platform provides: not
// the forge, the sign-in, the secret store, the registry or the VPN (README.md). This file is the program's frame: its version,
// the exit codes and the dispatch to the commands against a cluster (internal/cli). The hosting installs and updates it, so the
// program never looks for a newer release itself and makes no network call of its own.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/Yoink-Backup/yoink/deploy"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/cli"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/crdcheck"
	"github.com/Yoink-Backup/yoink/internal/deploycheck"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/help"
	"github.com/Yoink-Backup/yoink/internal/memlimit"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/permissions"
	"github.com/Yoink-Backup/yoink/internal/release"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/serve"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// version is the release's number, set by the release build (-X main.version=X.Y.Z); a build that is no release says so.
var version = release.Unreleased

const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

func main() {
	// the Kubernetes engine's wrapper in front of a container's entrypoint replaces itself with the entrypoint, before
	// anything of its own reaches the container's standard error (internal/replay EngineExec)
	if len(os.Args) > 1 && os.Args[1] == "engine-exec" {
		os.Exit(replay.EngineExec(os.Args[2:]))
	}
	// the Kubernetes engine's isolation gate, the init container of a Pod of a restricted network
	// (internal/replay EngineIsolated)
	if len(os.Args) > 1 && os.Args[1] == "engine-isolated" {
		os.Exit(replay.EngineIsolated(os.Args[2:]))
	}
	// in a container, the garbage collector keeps the heap below the container's memory limit (internal/memlimit)
	if limit, err := memlimit.Apply(); err != nil {
		terminal.Warn(os.Stderr, "no soft memory limit: %v", err)
	} else if limit > 0 {
		fmt.Fprintf(os.Stderr, "yoink: soft memory limit %d MiB, %.0f%% of the container's\n", limit>>20, memlimit.Ratio*100)
	}
	// Ctrl-C and SIGTERM cancel the command's context, so a command stops at its next request
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run executes one command line and returns its exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		overview(stderr)
		return exitUsage
	}
	if len(args) == 2 && help.Asked(args[1]) {
		if c, g, ok := help.Find(args[0]); ok && c.NoFlags {
			help.PrintCommand(stdout, c, g, nil)
			return exitOK
		}
	}
	switch args[0] {
	case "--offline":
		return offline.Main(ctx, args[1:], offlineEnv(stdout, stderr))
	case "version", "--version", "-version":
		return versionCommand(args[1:], stdout, stderr)
	case "permissions":
		if len(args) > 1 {
			return misuse(stderr, args[0], errNoArguments)
		}
		document, err := permissions.Document(version)
		if err != nil {
			return fail(stderr, err)
		}
		_, _ = stdout.Write(document)
		return exitOK
	case "crds":
		if len(args) > 1 {
			return misuse(stderr, args[0], errNoArguments)
		}
		bundle, err := crdcheck.Bundle(deploy.CRDs)
		if err != nil {
			return fail(stderr, err)
		}
		_, _ = stdout.Write(bundle)
		return exitOK
	case "check-deployment":
		return checkDeployment(ctx, args[1:], os.Stdin, stdout, stderr)
	case "help", "--help", "-h":
		return helpCommand(ctx, args[1:], stdout, stderr)
	}
	switch {
	case args[0] == "report":
		return cli.Report(ctx, args[1:], stdout, stderr, cli.Cluster, version)
	case slices.Contains(cli.Commands, args[0]):
		return cli.Main(ctx, args, stdout, stderr, cli.Cluster)
	case slices.Contains(serve.Commands, args[0]):
		return serve.Main(ctx, args, stderr, version)
	default:
		return unknown(stderr, args[0])
	}
}

var errNoArguments = errors.New("the command takes no arguments")

// overview writes the help of the whole program. The in-cluster commands, which the chart runs and no person types, are
// named as a group only.
func overview(w io.Writer) {
	help.Overview(w, []help.Group{cli.Help, offline.Help, programHelp}, []help.Group{serve.Help})
}

// helpCommand is yoink help [<command>|<group>]: what the command prints when it is asked for its help.
func helpCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || help.Asked(args[0]) {
		overview(stdout)
		return exitOK
	}
	name := strings.Join(args, " ")
	if g, ok := help.FindGroup(strings.TrimPrefix(name, "--")); ok {
		help.PrintGroup(stdout, g)
		return exitOK
	}
	c, g, ok := help.Find(name)
	switch {
	case !ok:
		return unknown(stderr, name)
	case c.NoFlags:
		help.PrintCommand(stdout, c, g, nil)
		return exitOK
	}
	return run(ctx, append(strings.Fields(c.Name), "-h"), stdout, stderr)
}

func unknown(stderr io.Writer, name string) int {
	terminal.Fail(stderr, fmt.Errorf("unknown command %q", name))
	fmt.Fprintln(stderr, "Run yoink help for the commands.")
	return exitUsage
}

func misuse(stderr io.Writer, command string, problem error) int {
	help.Misuse(stderr, command, problem)
	return exitUsage
}

func fail(stderr io.Writer, err error) int {
	terminal.Fail(stderr, err)
	return exitFailed
}

// checkDeployment checks rendered manifests against this build (internal/deploycheck): it prints a line per container
// that fits and fails with every one that does not.
func checkDeployment(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flagset.New("check-deployment", flag.ContinueOnError)
	image := flags.String("image", "", "the image reference of this build the deployment pins, exactly as it renders it")
	switch err := flagset.Parse(flags, args, stdout); {
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case err != nil:
		return misuse(stderr, flags.Name(), err)
	case *image == "" || flags.NArg() > 1:
		return misuse(stderr, flags.Name(), errors.New("check-deployment needs --image and at most one file"))
	}
	manifests := stdin
	if flags.NArg() == 1 && flags.Arg(0) != "-" {
		f, err := os.Open(flags.Arg(0))
		if err != nil {
			return fail(stderr, err)
		}
		defer func() { _ = f.Close() }()
		manifests = f
	}
	lines, err := deploycheck.Check(manifests, *image, deployedProgram(ctx))
	for _, line := range lines {
		if fits, ok := strings.CutPrefix(line, "ok "); ok {
			terminal.Done(stdout, "ok", " %s", fits)
			continue
		}
		fmt.Fprintln(stdout, line)
	}
	if err != nil {
		return fail(stderr, err)
	}
	return exitOK
}

// deployedProgram is the build's in-cluster commands. A command line's flag set is the one it parses when asked for
// help (internal/flagset), on a context that is already cancelled and without a cluster, so it is exactly the set the
// command parses when it runs.
func deployedProgram(ctx context.Context) deploycheck.Program {
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return deploycheck.Program{
		Commands: serve.Commands, Subcommands: serve.Subcommands, Flagless: serve.Flagless, Files: serve.DeploymentFiles,
		Flags: func(line []string) (*flag.FlagSet, error) {
			return flagset.Capture(func() { serve.Main(ctx, append(line, "-h"), io.Discard, version) })
		},
		// the command's own checks of its arguments, on the same cancelled context: none reaches out
		Validate: func(line []string) error { return serve.Validate(ctx, line) },
		// the coordinator's checks of the policies and procedures of external points, as it builds their Jobs
		Declarations: coordinator.CheckExternalPoints,
		// the CRDs the build was generated with, whose fields its components write and read
		CRDs: deploy.CRDs,
	}
}

// versionCommand prints the version, the system and the newest backup format this build reads; it takes no options.
func versionCommand(args []string, stdout, stderr io.Writer) int {
	flags := flagset.New("version", flag.ContinueOnError)
	switch err := flagset.Parse(flags, args, stdout); {
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case err != nil:
		return misuse(stderr, flags.Name(), err)
	case flags.NArg() > 0:
		return misuse(stderr, flags.Name(), errNoArguments)
	}
	fmt.Fprintf(stdout, "yoink %s (%s/%s, backup format %d)\n", version, runtime.GOOS, runtime.GOARCH, release.BackupFormat)
	return exitOK
}

// offlineEnv is the offline commands' access to the world: the provider's object storage, the environment and the
// terminal, which asks for keys without echo.
func offlineEnv(stdout, stderr io.Writer) *offline.Env {
	stdin := bufio.NewReader(os.Stdin)
	return &offline.Env{
		In: os.Stdin, Out: stdout, Err: stderr, Now: time.Now, Version: version, Getenv: os.Getenv,
		Open: backend.Open,
		Secret: func(prompt string) (string, error) {
			fmt.Fprint(stderr, prompt)
			if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
				line, err := term.ReadPassword(fd)
				fmt.Fprintln(stderr)
				return strings.TrimSpace(string(line)), err
			}
			line, err := stdin.ReadString('\n')
			if err != nil && line == "" {
				return "", err
			}
			return strings.TrimSpace(line), nil
		},
	}
}
