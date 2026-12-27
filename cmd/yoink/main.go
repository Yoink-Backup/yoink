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
	"github.com/Yoink-Backup/yoink/internal/memlimit"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/permissions"
	"github.com/Yoink-Backup/yoink/internal/release"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/serve"
)

// version is the release's number, set by the release build (-X main.version=X.Y.Z); a build that is no release says so.
var version = release.Unreleased

const usage = `usage: yoink <command>

commands:
` + cli.Usage + `

offline, with nothing but the backups' buckets, a provider key and the escrowed key:
` + offline.Usage + `

the backup platform's own, in a cluster:
` + serve.Usage + `

` + programUsage

// programUsage is the usage of the commands about the program itself.
const programUsage = `  version      print the version, the system and the newest backup format it reads
  crds         print the CustomResourceDefinitions this build was generated with, one YAML document each
  permissions  print the Kubernetes API requests of each component, as RBAC rules by role, with this version
  check-deployment --image <ref> [<file>]   check a deployment's rendered manifests (a file, or standard input)
               against this build: every container of the image runs one of its commands with flags it takes, and
               every file a command reads at start is in the render and fits
  engine-exec  in a container of the kubernetes engine: connect the standard streams to its named pipes and run the
               container's entrypoint (--stdin, --stdout, --stderr <pipe> -- <program> [<argument>...])
  engine-isolated  in the init container of a kubernetes engine Pod of a restricted network: end once none of the
               addresses answers (--address <host>:<port>, --kubernetes-service, --node-port <port>, --timeout)
  help         print this text`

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
		fmt.Fprintln(os.Stderr, "yoink: warning: no soft memory limit:", err)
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
		fmt.Fprintln(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "--offline":
		return offline.Main(ctx, args[1:], offlineEnv(stdout, stderr))
	case "version", "--version", "-version":
		return versionCommand(args[1:], stdout, stderr)
	case "permissions":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "yoink: permissions takes no arguments\n%s\n", usage)
			return exitUsage
		}
		document, err := permissions.Document(version)
		if err != nil {
			fmt.Fprintf(stderr, "yoink permissions: %v\n", err)
			return exitFailed
		}
		_, _ = stdout.Write(document)
		return exitOK
	case "crds":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "yoink: crds takes no arguments\n%s\n", usage)
			return exitUsage
		}
		bundle, err := crdcheck.Bundle(deploy.CRDs)
		if err != nil {
			fmt.Fprintf(stderr, "yoink crds: %v\n", err)
			return exitFailed
		}
		_, _ = stdout.Write(bundle)
		return exitOK
	case "check-deployment":
		return checkDeployment(ctx, args[1:], os.Stdin, stdout, stderr)
	case "help", "--help", "-h":
		fmt.Fprintln(stdout, usage)
		return exitOK
	}
	switch {
	case args[0] == "report":
		return cli.Report(ctx, args[1:], stdout, stderr, cli.Cluster, version)
	case slices.Contains(cli.Commands, args[0]):
		return cli.Main(ctx, args, stdout, stderr, cli.Cluster)
	case slices.Contains(serve.Commands, args[0]):
		return serve.Main(ctx, args, stderr, version)
	default:
		fmt.Fprintf(stderr, "yoink: unknown command %q\n%s\n", args[0], usage)
		return exitUsage
	}
}

// checkDeployment checks rendered manifests against this build (internal/deploycheck): it prints a line per container
// that fits and fails with every one that does not.
func checkDeployment(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flagset.New("check-deployment", flag.ContinueOnError)
	flags.SetOutput(stderr)
	image := flags.String("image", "", "the image reference of this build the deployment pins, exactly as it renders it")
	if err := flags.Parse(args); err != nil || *image == "" || flags.NArg() > 1 {
		fmt.Fprintf(stderr, "usage: yoink check-deployment --image <ref> [<file>]\n")
		return exitUsage
	}
	manifests := stdin
	if flags.NArg() == 1 && flags.Arg(0) != "-" {
		f, err := os.Open(flags.Arg(0))
		if err != nil {
			fmt.Fprintf(stderr, "yoink check-deployment: %v\n", err)
			return exitFailed
		}
		defer func() { _ = f.Close() }()
		manifests = f
	}
	lines, err := deploycheck.Check(manifests, *image, deployedProgram(ctx))
	for _, line := range lines {
		fmt.Fprintln(stdout, line)
	}
	if err != nil {
		fmt.Fprintf(stderr, "yoink check-deployment: %v\n", err)
		return exitFailed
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
	flags.SetOutput(stderr)
	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() > 0 {
		fmt.Fprintf(stderr, "yoink: version takes no arguments\n%s\n", usage)
		return exitUsage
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
