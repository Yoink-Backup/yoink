//go:build linux

package replay_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
)

// e2eImage is the image the engine's end-to-end test runs, upstream and by digest: postgres:17.12-trixie, which brings
// a shell and the tools the test runs.
const e2eImage = "docker.io/library/postgres@sha256:e711be2c7ff64c9eb8883fc87571621be6caa2f943d825a49e5d20ac5b0221d7"

// TestKubernetesEngineInK3s runs the engine against a throwaway k3s cluster in a privileged container whose node sees
// the test's directory at the same path, as a runner's Pod and its steps share their claim: a namespace that enforces
// Pod Security "restricted", the directory as a PersistentVolume and its claim. It needs YOINK_KUBERNETES_E2E=1 and a
// container engine that runs privileged containers (YOINK_ENGINE).
func TestKubernetesEngineInK3s(t *testing.T) {
	if os.Getenv("YOINK_KUBERNETES_E2E") != "1" {
		t.Skip("set YOINK_KUBERNETES_E2E=1 to run the kubernetes engine against k3s (a privileged container)")
	}
	engine, err := replay.NewCLI(os.Getenv("YOINK_ENGINE"))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "yoink-k8s-engine-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(engine.Program, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", engine.Program, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	name := "yoink-k8s-engine-" + strings.ToLower(fmt.Sprint(time.Now().UnixNano()%1e8))
	docker("run", "--detach", "--name", name, "--privileged", "--tmpfs", "/run", "--tmpfs", "/var/run", "--volume", "/var/lib/rancher/k3s", "--volume", dir+":"+dir,
		containertest.K3s, "server", "--disable=traefik,metrics-server,servicelb", "--node-name", "node", "--tls-san", "0.0.0.0")
	t.Cleanup(func() { _ = exec.Command(engine.Program, "rm", "--force", "--volumes", name).Run() })
	ip := docker("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, args := range [][]string{
			{"kubectl", "get", "pods,pvc,pv", "--all-namespaces", "-o", "wide"},
			{"kubectl", "describe", "pods", "--namespace", "runner"},
			{"kubectl", "get", "events", "--all-namespaces", "--sort-by", ".lastTimestamp"},
			{"kubectl", "get", "networkpolicies,pods", "--namespace", "runner", "--show-labels"},
			{"iptables-save"},
		} {
			out, _ := exec.Command(engine.Program, append([]string{"exec", name}, args...)...).CombinedOutput()
			t.Logf("%s:\n%s", strings.Join(args, " "), out)
		}
		// what k3s's network policy controller said
		logs, _ := exec.Command(engine.Program, "logs", name).CombinedOutput()
		for _, line := range strings.Split(string(logs), "\n") {
			if strings.Contains(strings.ToLower(line), "netpol") || strings.Contains(strings.ToLower(line), "network policy") || strings.Contains(line, "iptables") {
				t.Log(line)
			}
		}
	})
	var kubeconfig string
	for kubeconfig == "" && ctx.Err() == nil {
		out, err := exec.Command(engine.Program, "exec", name, "cat", "/etc/rancher/k3s/k3s.yaml").Output()
		if err == nil {
			kubeconfig = strings.ReplaceAll(string(out), "https://127.0.0.1:6443", "https://"+ip+":6443")
			continue
		}
		if running := docker("inspect", "--format", "{{.State.Running}}", name); running != "true" {
			logs, _ := exec.Command(engine.Program, "logs", "--tail", "40", name).CombinedOutput()
			t.Fatalf("k3s stopped:\n%s", logs)
		}
		time.Sleep(time.Second)
	}
	config, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfig))
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for ctx.Err() == nil {
		sa, err := client.CoreV1().ServiceAccounts("default").Get(ctx, "default", metav1.GetOptions{})
		node, nerr := client.CoreV1().Nodes().Get(ctx, "node", metav1.GetOptions{})
		if err == nil && sa != nil && nerr == nil && ready(node) {
			break
		}
		time.Sleep(time.Second)
	}
	ns := &core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "runner", Labels: map[string]string{"pod-security.kubernetes.io/enforce": "restricted"}}}
	if _, err := client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pv := &core.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "runs"}, Spec: core.PersistentVolumeSpec{
		Capacity: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}, AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce},
		PersistentVolumeSource: core.PersistentVolumeSource{HostPath: &core.HostPathVolumeSource{Path: dir}}, StorageClassName: "manual",
		ClaimRef: &core.ObjectReference{Namespace: "runner", Name: "runs"},
	}}
	if _, err := client.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	class := "manual"
	pvc := &core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "runs", Namespace: "runner"}, Spec: core.PersistentVolumeClaimSpec{
		AccessModes: []core.PersistentVolumeAccessMode{core.ReadWriteOnce}, StorageClassName: &class, VolumeName: "runs",
		Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}},
	}}
	if _, err := client.CoreV1().PersistentVolumeClaims("runner").Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(replay.SetExecutable(replaytest.Worker(t, "../..", t.TempDir())))
	k, err := replay.NewKubernetes(client, config, replay.KubernetesOptions{
		Namespace: "runner", Claim: "runs", Root: dir, Node: "node", User: int64(os.Getuid()), Group: int64(os.Getgid()), PendingTimeout: 4 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "step", "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "in-work"), []byte("a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	step := func(network, script string) replay.Container {
		return replay.Container{Name: "engine-e2e-" + strings.ToLower(fmt.Sprint(time.Now().UnixNano()%1e8)), Image: e2eImage, Network: network,
			Entrypoint: "/bin/bash", Args: []string{"-c", script}, Workdir: "/work", Security: coordinator.ContainerSecurity(0, nil),
			Mounts: []replay.Mount{{Source: work, Target: "/work"}}, Tmpfs: []string{"/tmp"}, Secrets: map[string]string{"A_SECRET": "the secret"}}
	}

	t.Run("a step streams its input and output and ends with its exit code", func(t *testing.T) {
		var out, errOut bytes.Buffer
		c := step("none", `cat; cat in-work; echo " $A_SECRET"; echo to-stderr >&2; echo written > out; exit 7`)
		code, err := k.Run(ctx, c, strings.NewReader("input "), &out, &errOut)
		if err != nil || code != 7 {
			t.Fatalf("exit %d %v: %s", code, err, errOut.String())
		}
		if out.String() != "input a file the secret\n" || errOut.String() != "to-stderr\n" {
			t.Fatalf("stdout %q stderr %q", out.String(), errOut.String())
		}
		if got, err := os.ReadFile(filepath.Join(work, "out")); err != nil || string(got) != "written\n" {
			t.Fatalf("the step's file: %q %v", got, err)
		}
	})
	t.Run("a step that prints and exits at once loses none of its output, its streams in one writer or two", func(t *testing.T) {
		for i := range 10 {
			var out, errOut bytes.Buffer
			second := io.Writer(&errOut)
			if i%2 == 1 {
				second = &out
			}
			code, err := k.Run(ctx, step("", fmt.Sprintf(`echo out-%d; echo err-%d >&2`, i, i)), nil, &out, second)
			lines, errLines := []string{fmt.Sprintf("out-%d", i)}, []string{fmt.Sprintf("err-%d", i)}
			if i%2 == 1 {
				// one writer: both lines, in either order
				lines, errLines = append(errLines, lines...), nil
			}
			got := strings.Fields(out.String())
			slices.Sort(got)
			slices.Sort(lines)
			if err != nil || code != 0 || !slices.Equal(got, lines) || !slices.Equal(strings.Fields(errOut.String()), errLines) {
				t.Fatalf("run %d: exit %d %v, stdout %q, stderr %q", i, code, err, out.String(), errOut.String())
			}
		}
	})
	// at once as the step starts, by address (no name to resolve, so no failed lookup passes for isolation): the API
	// server's Service and the node's API server, each line "<target> <exit code> <error output>"
	probe := `for target in "$KUBERNETES_SERVICE_HOST/$KUBERNETES_SERVICE_PORT" "` + ip + `/6443"; do
  err=$(timeout 3 bash -c "</dev/tcp/$target" 2>&1); code=$?; echo "$target $code ${err//$'\n'/ }"; done`
	isolated := func(t *testing.T, network string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if code, err := k.Run(ctx, step(network, probe), nil, &out, &errOut); err != nil || code != 0 {
			t.Fatalf("network %s: exit %d %v: %s %s", network, code, err, out.String(), errOut.String())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		for _, line := range lines {
			fields := strings.SplitN(line, " ", 3)
			refused := len(fields) == 3 && (strings.Contains(fields[2], "Connection refused") || strings.Contains(fields[2], "No route to host") ||
				strings.Contains(fields[2], "Network is unreachable"))
			// 124: timeout ended the connect, which the network dropped
			if len(fields) < 2 || !(fields[1] == "124" || (fields[1] != "0" && refused)) {
				t.Errorf("network %s: a step that connects as it starts got through or failed otherwise: %q", network, line)
			}
		}
		if len(lines) != 2 {
			t.Errorf("network %s: probe output %q", network, out.String())
		}
	}
	t.Run("the network none reaches nothing from the step's first moment", func(t *testing.T) { isolated(t, "none") })
	t.Run("an internal network reaches nothing outside it from the step's first moment", func(t *testing.T) {
		if err := k.CreateNetwork(ctx, "engine-e2e-internal", true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = k.RemoveNetwork(context.Background(), "engine-e2e-internal") })
		isolated(t, "engine-e2e-internal")
	})
	t.Run("the default network reaches the API server", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if code, err := k.Run(ctx, step("", probe), nil, &out, &errOut); err != nil || code != 0 || strings.Count(out.String(), " 0 ") != 2 {
			t.Fatalf("default network: exit %d %v: %s %s", code, err, out.String(), errOut.String())
		}
	})
	t.Run("a service runs until removed and answers its readiness command", func(t *testing.T) {
		svc := step("", "")
		svc.Entrypoint, svc.Args, svc.Alias = "/bin/sleep", []string{"600"}, "engine-e2e-service"
		if err := k.Start(ctx, svc); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = k.Remove(context.Background(), svc.Name) })
		deadline := time.Now().Add(4 * time.Minute)
		for {
			if running, _ := k.Running(ctx, svc.Name); running {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("not running: %s", k.Logs(ctx, svc.Name))
			}
			time.Sleep(time.Second)
		}
		if code, err := k.Exec(ctx, svc.Name, []string{"true"}); err != nil || code != 0 {
			t.Fatalf("true: %d %v", code, err)
		}
		if code, err := k.Exec(ctx, svc.Name, []string{"sh", "-c", "exit 4"}); err != nil || code != 4 {
			t.Fatalf("exit 4: %d %v", code, err)
		}
		if err := k.Remove(ctx, svc.Name); err != nil {
			t.Fatal(err)
		}
	})
	if pods, err := client.CoreV1().Pods("runner").List(ctx, metav1.ListOptions{}); err != nil || len(pods.Items) != 0 {
		t.Fatalf("pods left: %v %v", pods, err)
	}
}

func ready(node *core.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == core.NodeReady {
			return c.Status == core.ConditionTrue
		}
	}
	return false
}
