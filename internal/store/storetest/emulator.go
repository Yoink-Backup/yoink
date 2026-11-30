package storetest

import (
	"bytes"
	"cmp"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Emulator is an image of a backend's emulator, pinned by digest, that the drivers' tests run with docker.
type Emulator struct {
	Image string   // <repository>@sha256:<digest>
	Port  string   // the container's port the backend serves
	Args  []string // the container's command
	Mount string   // a directory mounted read-only at /yoink, empty for none
	Env   map[string]string
	Tmpfs []string // directories the container gets empty and writable
}

// Start runs an emulator for the test and returns its base URL, http://127.0.0.1:<port>. It skips the test unless
// YOINK_STORE_EMULATORS=1 (the pipeline's emulators job); DOCKER names another docker-compatible CLI, such as podman.
func Start(t *testing.T, e Emulator) string {
	t.Helper()
	if os.Getenv("YOINK_STORE_EMULATORS") != "1" {
		t.Skip("set YOINK_STORE_EMULATORS=1 to run the backends' emulators")
	}
	docker := cmp.Or(os.Getenv("DOCKER"), "docker")
	name := "yoink-emulator-" + strings.ToLower(strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())) + "-" + e.Port
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(docker, args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s %s: %v\n%s", docker, strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	args := []string{"run", "-d", "--rm", "--name", name, "-p", "127.0.0.1::" + e.Port}
	if e.Mount != "" {
		args = append(args, "-v", e.Mount+":/yoink:ro")
	}
	for _, dir := range e.Tmpfs {
		args = append(args, "--tmpfs", dir)
	}
	for k, v := range e.Env {
		args = append(args, "-e", k+"="+v)
	}
	run(append(append(args, e.Image), e.Args...)...)
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", name).Run() })
	address := strings.Fields(run("port", name, e.Port))[0]
	base := "http://" + strings.Replace(address, "0.0.0.0", "127.0.0.1", 1)
	return base
}

// WaitReady waits until url answers, any status, for at most a minute.
func WaitReady(t *testing.T, client *http.Client, url string) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; {
		if resp, err := client.Get(url); err == nil {
			resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not answer", url)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
