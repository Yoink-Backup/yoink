// Package containertest runs a procedure's containers in tests exactly as the coordinator runs them in a cluster: the
// platform's security context (coordinator.ContainerSecurity: the step user or the runtime's, every capability dropped
// and the runtime's added back, no privilege escalation, a read-only root file system), through the offline replay's
// engine (podman or docker). A procedure test that starts its step or recovery service containers through it fails
// on an image that cannot run under that context, before a restore test in a cluster does.
package containertest

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

// K3s is the upstream k3s image of the tests' throwaway Kubernetes clusters: rancher/k3s:v1.37.1-k3s1.
const K3s = "docker.io/rancher/k3s@sha256:8d298cb81ca94e875d31e804e5aa10b56355d1d7d95d7e1ef8a8d9239f15ada0"

// Platform runs containers as the coordinator does, with its engine.
type Platform struct {
	t      *testing.T
	Engine *replay.CLI
}

// New finds the engine: DOCKER or YOINK_ENGINE names podman or docker (a path or a name), else podman, else docker.
func New(t *testing.T) *Platform {
	t.Helper()
	name := cmp.Or(os.Getenv("DOCKER"), os.Getenv("YOINK_ENGINE"))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	engine, err := replay.NewCLI(name)
	if err != nil {
		t.Fatal(err)
	}
	return &Platform{t: t, Engine: engine}
}

// secured is c with a unique name and the platform's security context, the step user's unless c names one.
func secured(c replay.Container) replay.Container {
	if c.Name == "" {
		c.Name = "yoink-test-" + strings.ToLower(rand.Text()[:10])
	}
	if c.Security == nil {
		c.Security = coordinator.ContainerSecurity(0, nil)
	}
	return c
}

// Run runs a container to its end as a step's container runs, with stdin, and returns its standard output; a
// non-zero exit is an error that carries its standard error.
func (p *Platform) Run(c replay.Container, stdin []byte) (string, error) {
	c = secured(c)
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	code, err := p.Engine.Run(context.Background(), c, in, &out, &errOut)
	if err == nil && code != 0 {
		err = fmt.Errorf("%s exited with code %d: %s", c.Image, code, strings.TrimSpace(errOut.String()))
	}
	return out.String(), err
}

// Start starts a detached container as a recovery service's runs, removed when the test ends, and returns its name.
func (p *Platform) Start(c replay.Container) string {
	p.t.Helper()
	c = secured(c)
	if err := p.Engine.Start(context.Background(), c); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = p.Engine.Remove(context.Background(), c.Name) })
	return c.Name
}

// Ready runs argv in a started container until it succeeds twice in a row (a server's entrypoint may restart it once)
// or the timeout passes, which fails the test with the container's last log lines.
func (p *Platform) Ready(name string, argv []string, timeout time.Duration) {
	p.t.Helper()
	passed := 0
	for deadline := time.Now().Add(timeout); passed < 2; time.Sleep(time.Second) {
		code, err := p.Engine.Exec(context.Background(), name, argv)
		if err == nil && code == 0 {
			passed++
		} else {
			passed = 0
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("%s was not ready within %s:\n%s", name, timeout, p.Engine.Logs(context.Background(), name))
		}
	}
}

// Address is the host's loopback address and port a started container's port is published at (Container.Publish).
func (p *Platform) Address(name, port string) string {
	p.t.Helper()
	out, err := exec.Command(p.Engine.Program, "port", name, port).Output()
	fields := strings.Fields(string(out))
	if err != nil || len(fields) == 0 {
		p.t.Fatalf("%s publishes no port %s: %v", name, port, err)
	}
	return fields[0]
}

// Network creates a network for the test, removed when it ends.
func (p *Platform) Network(internal bool) string {
	p.t.Helper()
	name := "yoink-test-" + strings.ToLower(rand.Text()[:10])
	if err := p.Engine.CreateNetwork(context.Background(), name, internal); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = exec.Command(p.Engine.Program, "network", "rm", "-f", name).Run() })
	return name
}
