package replay

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
)

// The engine runs a container with exactly the security context the coordinator gives its container: the user, a
// read-only root file system, every capability dropped and the runtime's added back, no privilege escalation.
func TestTheEngineRunsAContainerWithThePlatformsSecurityContext(t *testing.T) {
	podman := &CLI{Program: "podman", Podman: true}
	got := strings.Join(podman.args(Container{Name: "s", Image: "i", Security: coordinator.ContainerSecurity(1000, []string{"NET_BIND_SERVICE"})}), " ")
	for _, want := range []string{"--read-only", "--cap-drop ALL", "--cap-add NET_BIND_SERVICE", "--security-opt no-new-privileges",
		"--userns keep-id:uid=1000,gid=65532", "--user 1000:65532"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q lacks %q", got, want)
		}
	}
	got = strings.Join(podman.args(Container{Name: "e", Image: "i", Join: "s", Security: coordinator.ContainerSecurity(0, nil)}), " ")
	if !strings.Contains(got, "--userns container:s --user 65532:65532") || !strings.Contains(got, "--network container:s") || strings.Contains(got, "--cap-add") {
		t.Fatalf("%q", got)
	}
	docker := &CLI{Program: "docker", UID: 1001, GID: 121}
	args := docker.args(Container{Name: "d", Image: "i", Security: coordinator.ContainerSecurity(0, nil)})
	if !slices.Contains(args, "1001:121") || !slices.Contains(args, "--read-only") {
		t.Fatalf("%v", args)
	}
	// no context is the platform's narrowest: every capability dropped
	if got := strings.Join(securityArgs(nil), " "); got != "--cap-drop ALL" {
		t.Fatalf("%q", got)
	}
}

// A step's container ends with its step: the engine's client of `run` ends with the step's context, but the container it
// attached to would keep running and keep acting, and its name would refuse the step's next run. A cancelled run removes
// its container, and a run first removes a container of its name that a killed program left behind.
func TestACancelledRunRemovesItsContainerAndARunReplacesALeftOne(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	program := filepath.Join(dir, "engine")
	script := "#!/bin/sh\necho \"$*\" >> " + calls + "\nif [ \"$1\" = run ]; then exec sleep 30; fi\n"
	if err := os.WriteFile(program, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	engine := &CLI{Program: program, Podman: true}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = engine.Run(ctx, Container{Name: "yoink-step-run", Image: "image"}, nil, io.Discard, io.Discard)
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || lines[0] != "rm --force yoink-step-run" || !strings.HasPrefix(lines[1], "run --rm --name yoink-step-run") || lines[2] != "rm --force yoink-step-run" {
		t.Fatalf("engine calls %q", lines)
	}
}
