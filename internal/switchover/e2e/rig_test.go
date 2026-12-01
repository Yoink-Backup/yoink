// Package e2e_test is the end-to-end test rig of the cluster switchover (docs/switchover.md): two throwaway
// Kubernetes clusters, each a privileged k3s container with its node, and beside them the outside world as containers:
// a PostgreSQL server whose databases and roles crossplane.io's SQL provider manages, an S3 object store that holds the
// backup repositories, an authoritative DNS server that takes signed updates from each cluster's external-dns, and a
// Git server with the clusters' configuration repository, which Argo CD in each cluster applies.
//
// Every API server writes an audit log, and the outside world logs its own changes (PostgreSQL's statement log, the
// object store's access log, the DNS server's update log). After every phase a scenario checks that the switchover
// fought no configuration manager: no object the run stamped was changed by another identity, no object was written
// alternately by two identities, no Application reports a difference, a pending prune or a shared resource, each
// external resource exists once per cluster and is written by one cluster only, and no DNS name was deleted or
// changed more than once.
//
// It runs privileged containers and pulls every image by digest, so it runs only with YOINK_SWITCHOVER_E2E=1 (the
// pipeline's switchover-e2e job) and a container engine that runs privileged containers with every cgroup controller
// (docker, or podman as root); YOINK_ENGINE names it. With YOINK_E2E_ARTIFACTS a failed scenario keeps its runs'
// journals and step logs in that directory, which the pipeline uploads.
package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
)

// The outside world's images, upstream and by digest.
const (
	// postgresImage is the PostgreSQL procedure's server image (procedures/postgres/values.yaml): postgres:17.12-trixie.
	postgresImage = "docker.io/library/postgres@sha256:e711be2c7ff64c9eb8883fc87571621be6caa2f943d825a49e5d20ac5b0221d7"
	// objectStoreImage is the object-set procedures' object store (procedures/object-sets/values.yaml): versitygw v1.11.0.
	objectStoreImage = "ghcr.io/versity/versitygw@sha256:5da5e2cd887eec7ae6ab1cd6f5099207c754964358ab6351da2a9d6b80507e4e"
	// awsCLIImage makes the object store's buckets: amazon/aws-cli 2.27.50.
	awsCLIImage = "docker.io/amazon/aws-cli@sha256:48c3d4212e2f5b0e24bdc6af7708f9412ce65425a79575e0f78b8f8c0dcd70ab"
	// dnsImage is the authoritative DNS server: internetsystemsconsortium/bind9:9.20.
	dnsImage = "docker.io/internetsystemsconsortium/bind9@sha256:978201d91548ec63c3b1c1befd5e6a3c9fa127f79f9058fd82d8e3493fe90ce1"
	// gitImage is the Git server: gitea/gitea:1.25-rootless.
	gitImage = "docker.io/gitea/gitea@sha256:be0b89adf2fc8657df508303d919c3be33e6413605882919f702177d62960c9a"
)

// lab is one scenario's engine, network, directory and step program.
type lab struct {
	t       *testing.T
	engine  *replay.CLI
	network string
	dir     string
	worker  string
}

func newLab(t *testing.T) *lab {
	t.Helper()
	if os.Getenv("YOINK_SWITCHOVER_E2E") != "1" {
		t.Skip("set YOINK_SWITCHOVER_E2E=1 to run the switchover's end-to-end rig (privileged containers)")
	}
	engine, err := replay.NewCLI(os.Getenv("YOINK_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{t: t, engine: engine, dir: t.TempDir()}
	keepOnFailure(t, l.dir)
	l.network = "yoink-sw-" + randomSuffix()
	l.run("network", "create", l.network)
	t.Cleanup(func() { _ = exec.Command(engine.Program, "network", "rm", "-f", l.network).Run() })
	l.worker = replaytest.Worker(t, "../../..", l.dir)
	return l
}

func randomSuffix() string { return strings.ToLower(rand.Text()[:8]) }

// try runs the engine with args and returns its standard output.
func (l *lab) try(stdin string, args ...string) (string, error) {
	cmd := exec.Command(l.engine.Program, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s %s: %w: %s", filepath.Base(l.engine.Program), strings.Join(args, " "), err, strings.TrimSpace(errOut.String()))
	}
	return out.String(), nil
}

// run runs the engine with args and fails the test on an error.
func (l *lab) run(args ...string) string {
	l.t.Helper()
	out, err := l.try("", args...)
	if err != nil {
		l.t.Fatal(err)
	}
	return out
}

// pull pulls images in parallel, so that the containers start without waiting for each other's downloads.
func (l *lab) pull(images ...string) {
	l.t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, len(images))
	for i, image := range images {
		wg.Go(func() {
			if _, err := l.try("", "pull", "--quiet", image); err != nil {
				errs[i] = err
			}
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		l.t.Fatal(err)
	}
}

// start starts a detached container on the lab's network under the alias name, removed with its volumes when the test
// ends; when the test failed, its last log lines go to the test's log first.
func (l *lab) start(name string, args ...string) string {
	l.t.Helper()
	container := name + "-" + randomSuffix()
	l.run(append([]string{"run", "--detach", "--name", container, "--network", l.network, "--network-alias", name}, args...)...)
	l.t.Cleanup(func() {
		if l.t.Failed() {
			l.t.Logf("%s's last log lines:\n%s", name, lastLines(l.logs(container), 40))
		}
		_ = exec.Command(l.engine.Program, "rm", "--force", "--volumes", container).Run()
	})
	return container
}

// logs is a container's standard output and error.
func (l *lab) logs(container string) string {
	out, _ := exec.Command(l.engine.Program, "logs", container).CombinedOutput()
	return string(out)
}

// ip is a container's address on the lab's network, which the clusters' Pods reach through their node.
func (l *lab) ip(container string) string {
	l.t.Helper()
	ip := strings.TrimSpace(l.run("inspect", "--format", fmt.Sprintf(`{{(index .NetworkSettings.Networks %q).IPAddress}}`, l.network), container))
	if ip == "" {
		l.t.Fatalf("%s has no address on %s", container, l.network)
	}
	return ip
}

// eventually calls check until it succeeds or the timeout passes, which fails the test with check's last error.
func (l *lab) eventually(what string, timeout time.Duration, check func() error) {
	l.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			l.t.Fatalf("%s did not happen within %s: %v", what, timeout, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// parallel runs the functions at once and fails the test with every error they return.
func (l *lab) parallel(fns ...func() error) {
	l.t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, len(fns))
	for i, fn := range fns {
		wg.Go(func() { errs[i] = fn() })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		l.t.Fatal(err)
	}
}

// waitFor is eventually's form for parallel: it returns check's last error after the timeout.
func waitFor(ctx context.Context, what string, timeout time.Duration, check func() error) error {
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("%s did not happen within %s: %w", what, timeout, err)
		}
		time.Sleep(2 * time.Second)
	}
}

func (l *lab) writeFile(name, content string) string {
	l.t.Helper()
	path := filepath.Join(l.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		l.t.Fatal(err)
	}
	return path
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
