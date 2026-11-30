package replay

import (
	"slices"
	"strings"
	"testing"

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
