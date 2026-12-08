package replay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
)

// Container is one container a replay starts: a step, a seed of a step's writable directory, or a recovery service.
type Container struct {
	Name, Image string
	// Network is the engine network it joins (empty: the engine's default), Alias its name there.
	Network, Alias string
	// Security is the container's security context, the platform's (coordinator.ContainerSecurity): its user (unset:
	// the step user), the capabilities it drops and adds, no privilege escalation and a read-only root file system.
	// The engine runs the container with exactly these.
	Security *core.SecurityContext
	// Join is a started container whose network namespace (and with podman its user namespace) it shares, as the
	// containers of one Pod do; Network and Alias are then unset.
	Join string
	// Entrypoint replaces the image's entrypoint when set; Args follow it (or the image's entrypoint).
	Entrypoint string
	Args       []string
	Mounts     []Mount
	// Tmpfs are private, empty writable directories.
	Tmpfs []string
	// Secrets are environment variables that hold credentials: the engine's command receives them in its own
	// environment and passes each by name (--env NAME), never on its command line, values of several lines included.
	Secrets map[string]string
	// Workdir is the program's working directory, empty for the image's.
	Workdir string
	// Publish are container ports published on the host's loopback address, for a test that reaches the container
	// from the host; a replay publishes none.
	Publish []string
}

// Mount is a host directory or file at a path of the container.
type Mount struct {
	Source, Target string
	ReadOnly       bool
}

// Engine runs a replay's containers: podman or docker through their command line, or a test's fake.
type Engine interface {
	// Pull fetches ref (repository@sha256:…) from its registry; the engine checks the digest.
	Pull(ctx context.Context, ref string) error
	// Load imports an OCI archive and returns a reference that runs the image whose manifest and configuration have
	// these digests.
	Load(ctx context.Context, archive, manifest, config string) (string, error)
	// CreateNetwork creates a network without a way out (internal) or the engine's ordinary one.
	CreateNetwork(ctx context.Context, name string, internal bool) error
	RemoveNetwork(ctx context.Context, name string) error
	// Run runs a container to its end and returns its exit code; stdin, stdout and stderr are the container's.
	Run(ctx context.Context, c Container, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	// Start starts a detached container.
	Start(ctx context.Context, c Container) error
	// Exec runs argv in a started container and returns its exit code.
	Exec(ctx context.Context, name string, argv []string) (int, error)
	// Running tells whether a started container still runs; Logs is what it wrote.
	Running(ctx context.Context, name string) (bool, error)
	Logs(ctx context.Context, name string) string
	Remove(ctx context.Context, name string) error
}

// CLI is an Engine through podman's or docker's command line. Every container runs as the cluster's step user
// (65532): podman maps the workstation's user to it, so that the run's directories stay the person's; docker runs as the
// workstation's own user and group, which owns them.
type CLI struct {
	Program string
	// Podman tells whether Program is podman.
	Podman bool
	// UID and GID are the workstation user's, which docker containers run as.
	UID, GID int
}

var loadedIDs = regexp.MustCompile(`sha256:[0-9a-f]{64}`)

// stepUser is the user a step runs as in the cluster (coordinator.StepUser).
const stepUser = "65532"

// NewCLI finds the engine: name (podman or docker), or podman, else docker, on PATH. A docker command that is podman
// counts as podman.
func NewCLI(name string) (*CLI, error) {
	candidates := []string{"podman", "docker"}
	if name != "" {
		if name != "podman" && name != "docker" {
			return nil, fmt.Errorf("the container engine is podman or docker, not %q", name)
		}
		candidates = []string{name}
	}
	for _, c := range candidates {
		path, err := exec.LookPath(c)
		if err != nil {
			continue
		}
		// a docker command may be podman's (podman-docker), whose containers run as podman's do: Docker's own says
		// "Docker version …, build …", podman's "<name> version …"
		version, _ := exec.Command(path, "--version").Output()
		podman := c == "podman" || !strings.HasPrefix(string(version), "Docker version")
		return &CLI{Program: path, Podman: podman, UID: os.Getuid(), GID: os.Getgid()}, nil
	}
	return nil, fmt.Errorf("no container engine found: install podman or docker (looked for %s)", strings.Join(candidates, ", "))
}

func (e *CLI) command(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, e.Program, args...)
}

func (e *CLI) run(ctx context.Context, args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := e.command(ctx, args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", filepath.Base(e.Program), args[0], err, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

// Pull implements Engine.
func (e *CLI) Pull(ctx context.Context, ref string) error {
	_, err := e.run(ctx, "pull", "--quiet", ref)
	return err
}

// Load implements Engine: the archive has no name, so the image is found by its configuration's digest (podman's and
// docker's image ID) or, with docker's containerd store, by its manifest's.
func (e *CLI) Load(ctx context.Context, archive, manifest, config string) (string, error) {
	out, err := e.run(ctx, "load", "--input", archive)
	if err != nil {
		return "", err
	}
	// the ID the engine names after loading ("Loaded image ID: sha256:…", podman's "Loaded image: sha256:…"), else the
	// configuration's and the manifest's digest
	candidates := append(loadedIDs.FindAllString(out, -1), config, manifest)
	for _, ref := range candidates {
		if _, err := e.run(ctx, "image", "inspect", "--format", "{{.Id}}", ref); err == nil {
			return ref, nil
		}
	}
	return "", fmt.Errorf("the engine loaded the archive (%s), but holds no image %s", strings.TrimSpace(out), manifest)
}

// CreateNetwork implements Engine.
func (e *CLI) CreateNetwork(ctx context.Context, name string, internal bool) error {
	args := []string{"network", "create"}
	if internal {
		args = append(args, "--internal")
	}
	_, err := e.run(ctx, append(args, name)...)
	return err
}

// RemoveNetwork implements Engine.
func (e *CLI) RemoveNetwork(ctx context.Context, name string) error {
	_, err := e.run(ctx, "network", "rm", name)
	return err
}

// args are a container's options: the step user, no privilege, a read-only root file system and its mounts.
func (e *CLI) args(c Container) []string {
	args := append([]string{"--name", c.Name}, securityArgs(c.Security)...)
	user := stepUser
	if c.Security != nil && c.Security.RunAsUser != nil {
		user = strconv.FormatInt(*c.Security.RunAsUser, 10)
	}
	switch {
	case e.Podman && c.Join != "":
		args = append(args, "--userns", "container:"+c.Join, "--user", user+":"+stepUser)
	case e.Podman:
		args = append(args, "--userns", "keep-id:uid="+user+",gid="+stepUser, "--user", user+":"+stepUser)
	default:
		args = append(args, "--user", strconv.Itoa(e.UID)+":"+strconv.Itoa(e.GID))
	}
	if c.Join != "" {
		args = append(args, "--network", "container:"+c.Join)
	}
	if c.Network != "" {
		args = append(args, "--network", c.Network)
	}
	if c.Alias != "" {
		args = append(args, "--network-alias", c.Alias)
	}
	for _, t := range c.Tmpfs {
		args = append(args, "--tmpfs", t+":rw,mode=1777")
	}
	for _, m := range c.Mounts {
		spec := m.Source + ":" + m.Target
		if m.ReadOnly {
			spec += ":ro"
		}
		args = append(args, "--volume", spec)
	}
	for _, k := range slices.Sorted(maps.Keys(c.Secrets)) {
		args = append(args, "--env", k)
	}
	for _, port := range c.Publish {
		args = append(args, "--publish", "127.0.0.1::"+port)
	}
	if c.Workdir != "" {
		args = append(args, "--workdir", c.Workdir)
	}
	if c.Entrypoint != "" {
		args = append(args, "--entrypoint", c.Entrypoint)
	}
	return append(append(args, c.Image), c.Args...)
}

// securityArgs are the engine's options of a security context: a read-only root file system, the capabilities it
// drops and adds and no privilege escalation, as the kubelet applies them. A container without one is refused by
// running with the platform's own (every capability dropped).
func securityArgs(s *core.SecurityContext) []string {
	if s == nil {
		s = &core.SecurityContext{Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
	}
	var args []string
	if s.ReadOnlyRootFilesystem != nil && *s.ReadOnlyRootFilesystem {
		args = append(args, "--read-only")
	}
	if s.Capabilities != nil {
		for _, c := range s.Capabilities.Drop {
			args = append(args, "--cap-drop", string(c))
		}
		for _, c := range s.Capabilities.Add {
			args = append(args, "--cap-add", string(c))
		}
	}
	if s.AllowPrivilegeEscalation != nil && !*s.AllowPrivilegeEscalation {
		args = append(args, "--security-opt", "no-new-privileges")
	}
	return args
}

// Run implements Engine. The container ends with the step: the engine's client ends with ctx, but the container it
// attached to would keep running and acting, so a cancelled run removes it, and a run first removes a container of its
// name that a killed program left behind, which would refuse it.
func (e *CLI) Run(ctx context.Context, c Container, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	e.removeContainer(c.Name)
	args := []string{"run", "--rm"}
	if stdin != nil {
		args = append(args, "--interactive")
	}
	cmd := e.command(ctx, append(args, e.args(c)...)...)
	cmd.Env = withSecrets(c.Secrets)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		e.removeContainer(c.Name)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// removeTimeout bounds the removal of a step's container, which runs after the step's own context ended.
const removeTimeout = time.Minute

// removeContainer stops and removes the container of the name, if there is one, with a context of its own; an engine
// that knows no such container answers an error, which is no failure here.
func (e *CLI) removeContainer(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	_, _ = e.run(ctx, "rm", "--force", name)
}

// Start implements Engine.
func (e *CLI) Start(ctx context.Context, c Container) error {
	var errOut bytes.Buffer
	cmd := e.command(ctx, append([]string{"run", "--detach"}, e.args(c)...)...)
	cmd.Env, cmd.Stdout, cmd.Stderr = withSecrets(c.Secrets), io.Discard, &errOut
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s run: %w: %s", filepath.Base(e.Program), err, strings.TrimSpace(errOut.String()))
	}
	return nil
}

// withSecrets is the engine command's environment: this program's and the container's secrets.
func withSecrets(secrets map[string]string) []string {
	env := os.Environ()
	for _, k := range slices.Sorted(maps.Keys(secrets)) {
		env = append(env, k+"="+secrets[k])
	}
	return env
}

// Exec implements Engine.
func (e *CLI) Exec(ctx context.Context, name string, argv []string) (int, error) {
	cmd := e.command(ctx, append([]string{"exec", name}, argv...)...)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return 0, err
}

// Running implements Engine.
func (e *CLI) Running(ctx context.Context, name string) (bool, error) {
	out, err := e.run(ctx, "inspect", "--format", "{{.State.Running}}", name)
	return strings.TrimSpace(out) == "true", err
}

// Logs implements Engine.
func (e *CLI) Logs(ctx context.Context, name string) string {
	var out bytes.Buffer
	cmd := e.command(ctx, "logs", name)
	cmd.Stdout, cmd.Stderr = &out, &out
	_ = cmd.Run()
	return out.String()
}

// Remove implements Engine.
func (e *CLI) Remove(ctx context.Context, name string) error {
	_, err := e.run(ctx, "rm", "--force", "--volumes", name)
	return err
}
