//go:build unix

package replay_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

const testNamespace = "runner"

// kubelet plays the node for the fake API server: for every Pod the engine creates it runs behave with the Pod's
// wrapper arguments translated to the claim's directory, then records the exit code as the container's terminated state.
type kubelet struct {
	t      *testing.T
	client *fake.Clientset
	root   string
	// behave is what the container does with its standard streams (already opened); it returns the exit code
	behave func(pod *core.Pod, stdin io.Reader, stdout, stderr io.Writer) int
	// pending, when set, keeps the Pod waiting with this reason instead of running it
	pending string
	// unschedulable, when set, keeps the Pod unscheduled with this message, as the scheduler reports it
	unschedulable string
	// isolationFails, when set, ends a Pod's init container with exit code 1 and this message, as its isolation gate
	// does when the network never isolates the Pod
	isolationFails string
	mu             sync.Mutex
	seen           []*core.Pod
}

func newEngine(t *testing.T) (*replay.Kubernetes, *kubelet) {
	t.Helper()
	root := t.TempDir()
	client := fake.NewClientset()
	k, err := replay.NewKubernetes(client, nil, replay.KubernetesOptions{
		Namespace: testNamespace, Claim: "runs", Root: root, Node: "node-a", User: 65532, Group: 65532,
		PendingTimeout: 2 * time.Second, Poll: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	kl := &kubelet{t: t, client: client, root: root}
	kl.behave = func(_ *core.Pod, stdin io.Reader, stdout, _ io.Writer) int {
		if stdin != nil {
			_, _ = io.Copy(stdout, stdin)
		}
		return 0
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go kl.run(ctx)
	return k, kl
}

// hostPath is the path of a container path of the Pod's first container below the claim's directory.
func (kl *kubelet) hostPath(pod *core.Pod, path string) string {
	c := pod.Spec.Containers[0]
	for _, m := range c.VolumeMounts {
		if m.Name != "claim" {
			continue
		}
		if path == m.MountPath {
			return filepath.Join(kl.root, m.SubPath)
		}
		if rest, ok := strings.CutPrefix(path, m.MountPath+"/"); ok {
			return filepath.Join(kl.root, m.SubPath, rest)
		}
	}
	kl.t.Errorf("%s is on no mount of the claim", path)
	return ""
}

func (kl *kubelet) run(ctx context.Context) {
	handled := map[string]bool{}
	for ctx.Err() == nil {
		pods, err := kl.client.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
		if err == nil {
			for i := range pods.Items {
				p := &pods.Items[i]
				if handled[string(p.UID)+p.Name] {
					continue
				}
				handled[string(p.UID)+p.Name] = true
				kl.mu.Lock()
				kl.seen = append(kl.seen, p.DeepCopy())
				kl.mu.Unlock()
				go kl.start(ctx, p.DeepCopy())
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (kl *kubelet) setStatus(ctx context.Context, pod *core.Pod, status core.PodStatus) {
	pod.Status = status
	_, _ = kl.client.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
}

func (kl *kubelet) start(ctx context.Context, pod *core.Pod) {
	c := pod.Spec.Containers[0]
	if kl.unschedulable != "" {
		kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodPending, Conditions: []core.PodCondition{{
			Type: core.PodScheduled, Status: core.ConditionFalse, Reason: core.PodReasonUnschedulable, Message: kl.unschedulable}}})
		return
	}
	if kl.isolationFails != "" && len(pod.Spec.InitContainers) > 0 {
		kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodFailed, InitContainerStatuses: []core.ContainerStatus{{
			Name: pod.Spec.InitContainers[0].Name, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Message: kl.isolationFails}}}},
			ContainerStatuses: []core.ContainerStatus{{Name: c.Name, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}}}})
		return
	}
	if kl.pending != "" {
		kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodPending, ContainerStatuses: []core.ContainerStatus{{
			Name: c.Name, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: kl.pending, Message: "no such image"}}}}})
		return
	}
	args := c.Command
	if len(args) < 2 || args[1] != "engine-exec" {
		// a container that runs without the wrapper: a service, which keeps running
		statuses := []core.ContainerStatus{}
		for _, cc := range pod.Spec.Containers {
			statuses = append(statuses, core.ContainerStatus{Name: cc.Name, State: core.ContainerState{Running: &core.ContainerStateRunning{}}})
		}
		kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodRunning, ContainerStatuses: statuses})
		return
	}
	paths := map[string]string{}
	for i := 2; i+1 < len(args) && args[i] != "--"; i += 2 {
		paths[args[i]] = kl.hostPath(pod, args[i+1])
	}
	kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodRunning, ContainerStatuses: []core.ContainerStatus{{Name: c.Name, State: core.ContainerState{Running: &core.ContainerStateRunning{}}}}})
	var stdin io.Reader
	if p, ok := paths["--stdin"]; ok {
		// as engine-exec opens it: without waiting for a writer (the engine's may have closed after a short input)
		f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			kl.t.Error(err)
			return
		}
		defer f.Close()
		stdin = f
	}
	stdout, err := os.OpenFile(paths["--stdout"], os.O_WRONLY, 0)
	if err != nil {
		kl.t.Error(err)
		return
	}
	stderr, err := os.OpenFile(paths["--stderr"], os.O_WRONLY, 0)
	if err != nil {
		kl.t.Error(err)
		return
	}
	code := kl.behave(pod, stdin, stdout, stderr)
	_ = stdout.Close()
	_ = stderr.Close()
	kl.setStatus(ctx, pod, core.PodStatus{Phase: core.PodSucceeded, ContainerStatuses: []core.ContainerStatus{{
		Name: c.Name, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: int32(code)}}}}})
}

func (kl *kubelet) pods() []*core.Pod {
	kl.mu.Lock()
	defer kl.mu.Unlock()
	return slices.Clone(kl.seen)
}

func stepContainer(t *testing.T, k *replay.Kubernetes, root string) replay.Container {
	t.Helper()
	work := filepath.Join(root, "runs", "step-1", "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	return replay.Container{
		Name: "sw-20261213-Step_1.action", Image: "registry.example/tool@sha256:" + strings.Repeat("a", 64),
		Entrypoint: "/bin/tool", Args: []string{"--flag", "value"}, Network: "none", Workdir: "/work",
		Security: coordinator.ContainerSecurity(0, nil),
		Mounts:   []replay.Mount{{Source: work, Target: "/work"}},
		Secrets:  map[string]string{"API_TOKEN": "s3cret"},
	}
}

func TestKubernetesRunsAContainerAsARestrictedPodAndStreamsItsStandardStreams(t *testing.T) {
	k, kl := newEngine(t)
	kl.behave = func(_ *core.Pod, stdin io.Reader, stdout, stderr io.Writer) int {
		in, _ := io.ReadAll(stdin)
		_, _ = io.WriteString(stdout, "out:"+string(in))
		_, _ = io.WriteString(stderr, "a message")
		return 3
	}
	c := stepContainer(t, k, kl.root)
	var out, errOut bytes.Buffer
	code, err := k.Run(context.Background(), c, strings.NewReader(strings.Repeat("x", 200000)), &out, &errOut)
	if err != nil || code != 3 {
		t.Fatalf("exit %d, %v", code, err)
	}
	if out.String() != "out:"+strings.Repeat("x", 200000) || errOut.String() != "a message" {
		t.Fatalf("stdout %d bytes, stderr %q", out.Len(), errOut.String())
	}
	pods := kl.pods()
	if len(pods) != 1 {
		t.Fatalf("%d pods", len(pods))
	}
	pod := pods[0]
	spec := pod.Spec
	if pod.Namespace != testNamespace || len(pod.Name) > 63 || strings.ToLower(pod.Name) != pod.Name || strings.ContainsAny(pod.Name, "_.") {
		t.Fatalf("pod %s/%s", pod.Namespace, pod.Name)
	}
	if spec.RestartPolicy != core.RestartPolicyNever || spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken ||
		spec.EnableServiceLinks == nil || *spec.EnableServiceLinks || spec.HostNetwork || spec.HostPID || spec.HostIPC {
		t.Fatalf("pod spec %+v", spec)
	}
	ps := spec.SecurityContext
	if ps == nil || ps.RunAsNonRoot == nil || !*ps.RunAsNonRoot || *ps.RunAsUser != 65532 || *ps.RunAsGroup != 65532 ||
		ps.SeccompProfile == nil || ps.SeccompProfile.Type != core.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod security %+v", ps)
	}
	cs := spec.Containers[0].SecurityContext
	if cs == nil || cs.AllowPrivilegeEscalation == nil || *cs.AllowPrivilegeEscalation || cs.Privileged != nil && *cs.Privileged ||
		!slices.Equal(cs.Capabilities.Drop, []core.Capability{"ALL"}) || cs.ReadOnlyRootFilesystem == nil || !*cs.ReadOnlyRootFilesystem {
		t.Fatalf("container security %+v", cs)
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || terms[0].MatchFields[0].Key != "metadata.name" || terms[0].MatchFields[0].Values[0] != "node-a" {
		t.Fatalf("node affinity %+v", terms)
	}
	main := spec.Containers[0]
	if main.Image != c.Image || main.WorkingDir != "/work" || main.Command[len(main.Command)-3] != "/bin/tool" ||
		!slices.Equal(main.Command[len(main.Command)-2:], []string{"--flag", "value"}) {
		t.Fatalf("container %+v", main)
	}
	var claim bool
	for _, v := range spec.Volumes {
		if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == "runs" {
			claim = true
		}
		if v.HostPath != nil {
			t.Fatalf("a host path: %+v", v)
		}
	}
	work := slices.IndexFunc(main.VolumeMounts, func(m core.VolumeMount) bool { return m.MountPath == "/work" })
	if !claim || work < 0 || main.VolumeMounts[work].SubPath != "runs/step-1/work" || main.VolumeMounts[work].ReadOnly {
		t.Fatalf("mounts %+v", main.VolumeMounts)
	}
	// the secret's value reaches the container from a Secret, never through the Pod's spec
	if strings.Contains(pod.String(), "s3cret") || len(main.Env) != 1 || main.Env[0].ValueFrom == nil || main.Env[0].ValueFrom.SecretKeyRef == nil {
		t.Fatalf("env %+v", main.Env)
	}
	// the Pod and its Secret are gone
	ctx := context.Background()
	if _, err := kl.client.CoreV1().Pods(testNamespace).Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the pod is left: %v", err)
	}
	if secrets, _ := kl.client.CoreV1().Secrets(testNamespace).List(ctx, metav1.ListOptions{}); len(secrets.Items) != 0 {
		t.Fatalf("secrets left: %d", len(secrets.Items))
	}
	// a container on network none: a policy that lets nothing in or out selects it
	policies, _ := kl.client.NetworkingV1().NetworkPolicies(testNamespace).List(ctx, metav1.ListOptions{})
	if !isolated(policies.Items, pod.Labels) {
		t.Fatalf("no policy isolates the pod: %+v", policies.Items)
	}
}

// isolated tells whether a policy without a rule selects the labels for both directions.
func isolated(policies []networking.NetworkPolicy, labels map[string]string) bool {
	for _, p := range policies {
		sel := p.Spec.PodSelector.MatchLabels
		matches := len(sel) > 0
		for k, v := range sel {
			matches = matches && labels[k] == v
		}
		if matches && len(p.Spec.Ingress) == 0 && len(p.Spec.Egress) == 0 && len(p.Spec.PolicyTypes) == 2 {
			return true
		}
	}
	return false
}

func TestKubernetesRefusesAWritableMountOutsideTheClaim(t *testing.T) {
	k, kl := newEngine(t)
	c := stepContainer(t, k, kl.root)
	c.Mounts = append(c.Mounts, replay.Mount{Source: t.TempDir(), Target: "/data"})
	if _, err := k.Run(context.Background(), c, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("%v", err)
	}
	if len(kl.pods()) != 0 {
		t.Fatal("a pod was created")
	}
}

func TestKubernetesStagesAReadOnlyFileOutsideTheClaim(t *testing.T) {
	k, kl := newEngine(t)
	program := filepath.Join(t.TempDir(), "yoink")
	if err := os.WriteFile(program, []byte("the step program"), 0o500); err != nil {
		t.Fatal(err)
	}
	c := stepContainer(t, k, kl.root)
	c.Mounts = append(c.Mounts, replay.Mount{Source: program, Target: "/tools/yoink", ReadOnly: true})
	var staged string
	kl.behave = func(pod *core.Pod, _ io.Reader, _, _ io.Writer) int {
		staged = kl.hostPath(pod, "/tools/yoink")
		return 0
	}
	if code, err := k.Run(context.Background(), c, nil, io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("exit %d, %v", code, err)
	}
	got, err := os.ReadFile(staged)
	if err != nil || string(got) != "the step program" || !strings.HasPrefix(staged, kl.root+string(filepath.Separator)) {
		t.Fatalf("staged %s: %q %v", staged, got, err)
	}
}

func TestKubernetesFailsAContainerWhoseImageNeverStarts(t *testing.T) {
	k, kl := newEngine(t)
	kl.pending = "ImagePullBackOff"
	_, err := k.Run(context.Background(), stepContainer(t, k, kl.root), nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "ImagePullBackOff") || !strings.Contains(err.Error(), "no such image") {
		t.Fatalf("%v", err)
	}
	if pods, _ := kl.client.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("the pod is left")
	}
}

func TestKubernetesRemovesThePodWhenTheRunIsCancelled(t *testing.T) {
	k, kl := newEngine(t)
	started := make(chan struct{})
	kl.behave = func(_ *core.Pod, _ io.Reader, _, _ io.Writer) int {
		close(started)
		time.Sleep(time.Hour)
		return 0
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	if _, err := k.Run(ctx, stepContainer(t, k, kl.root), nil, io.Discard, io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if pods, _ := kl.client.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("the pod is left")
	}
}

func TestKubernetesStartsAServiceAndItsJoinedContainersAsOnePod(t *testing.T) {
	k, kl := newEngine(t)
	ctx := context.Background()
	if err := k.CreateNetwork(ctx, "yoink-replay-abc", true); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(kl.root, "replay", "data")
	_ = os.MkdirAll(data, 0o700)
	server := replay.Container{Name: "yoink-replay-abc-target-db", Image: "registry.example/db@sha256:" + strings.Repeat("b", 64),
		Network: "yoink-replay-abc", Alias: "target-db", Args: []string{"-c", "x"}, Tmpfs: []string{"/var/run/db"},
		Security: coordinator.ContainerSecurity(0, nil), Mounts: []replay.Mount{{Source: data, Target: "/data"}}, Secrets: map[string]string{"PASSWORD": "p"}}
	sidecar := replay.Container{Name: "yoink-replay-abc-target-db-exporter", Image: "registry.example/exp@sha256:" + strings.Repeat("c", 64),
		Join: server.Name, Security: coordinator.ContainerSecurity(0, nil), Mounts: []replay.Mount{{Source: data, Target: "/data"}}}
	if err := k.Start(ctx, server); err != nil {
		t.Fatal(err)
	}
	if err := k.Start(ctx, sidecar); err != nil {
		t.Fatal(err)
	}
	var execs [][]string
	k.Execute = func(_ context.Context, pod, container string, argv []string) (int, error) {
		execs = append(execs, append([]string{pod, container}, argv...))
		return 0, nil
	}
	if code, err := k.Exec(ctx, server.Name, []string{"pg_isready"}); err != nil || code != 0 {
		t.Fatalf("exec %d %v", code, err)
	}
	pods, _ := kl.client.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
	if len(pods.Items) != 1 || len(pods.Items[0].Spec.Containers) != 2 {
		t.Fatalf("pods %+v", pods.Items)
	}
	pod := pods.Items[0]
	if len(execs) != 1 || execs[0][0] != pod.Name || execs[0][1] != pod.Spec.Containers[0].Name {
		t.Fatalf("execs %v", execs)
	}
	if len(pod.Spec.Containers[0].Command) != 0 || !slices.Equal(pod.Spec.Containers[0].Args, []string{"-c", "x"}) {
		t.Fatalf("a service runs its image's entrypoint: %+v", pod.Spec.Containers[0])
	}
	svc, err := kl.client.CoreV1().Services(testNamespace).Get(ctx, "target-db", metav1.GetOptions{})
	if err != nil || svc.Spec.ClusterIP != core.ClusterIPNone || len(svc.Spec.Selector) == 0 {
		t.Fatalf("alias %+v %v", svc, err)
	}
	for k, v := range svc.Spec.Selector {
		if pod.Labels[k] != v {
			t.Fatalf("the alias selects %v, the pod has %v", svc.Spec.Selector, pod.Labels)
		}
	}
	policy, err := kl.client.NetworkingV1().NetworkPolicies(testNamespace).Get(ctx, "yoink-network-yoink-replay-abc", metav1.GetOptions{})
	if err != nil || len(policy.Spec.Ingress) != 1 || policy.Spec.PodSelector.MatchLabels == nil {
		t.Fatalf("network %+v %v", policy, err)
	}
	for k, v := range policy.Spec.PodSelector.MatchLabels {
		if pod.Labels[k] != v {
			t.Fatalf("the network selects %v, the pod has %v", policy.Spec.PodSelector.MatchLabels, pod.Labels)
		}
	}
	// an internal network reaches nothing outside it but name lookups
	for _, e := range policy.Spec.Egress {
		if len(e.To) == 0 && (len(e.Ports) == 0 || e.Ports[0].Port.IntVal != 53) {
			t.Fatalf("egress %+v", e)
		}
	}
	// the node reports the Pod running after a moment
	deadline := time.Now().Add(2 * time.Second)
	for {
		running, err := k.Running(ctx, server.Name)
		if err == nil && running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("running %v %v", running, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := k.Remove(ctx, sidecar.Name); err != nil {
		t.Fatal(err)
	}
	if err := k.Remove(ctx, server.Name); err != nil {
		t.Fatal(err)
	}
	if err := k.RemoveNetwork(ctx, "yoink-replay-abc"); err != nil {
		t.Fatal(err)
	}
	if pods, _ := kl.client.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("the pod is left")
	}
	if _, err := kl.client.CoreV1().Services(testNamespace).Get(ctx, "target-db", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the alias is left: %v", err)
	}
	if secrets, _ := kl.client.CoreV1().Secrets(testNamespace).List(ctx, metav1.ListOptions{}); len(secrets.Items) != 0 {
		t.Fatal("the secret is left")
	}
}

func TestKubernetesTakesImagesFromTheirRegistryOnly(t *testing.T) {
	k, _ := newEngine(t)
	if err := k.Pull(context.Background(), "registry.example/tool@sha256:"+strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Load(context.Background(), "image.tar", "sha256:m", "sha256:c"); err == nil {
		t.Fatal("an archive was loaded")
	}
}

func TestKubernetesFromEnvironmentNeedsTheClaimAndItsPath(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	_ = os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://api.example:6443"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: c, context: {cluster: c, user: u, namespace: from-config}}]
current-context: c
`), 0o600)
	t.Setenv("KUBECONFIG", kubeconfig)
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if _, err := replay.KubernetesFromEnvironment(getenv); err == nil || !strings.Contains(err.Error(), "PersistentVolumeClaim") {
		t.Fatalf("%v", err)
	}
	env[replay.EnvClaim], env[replay.EnvRoot] = "runs", t.TempDir()
	if os.Getuid() == 0 {
		t.Skip("the engine refuses root, which this test runs as")
	}
	if _, err := replay.KubernetesFromEnvironment(getenv); err != nil {
		t.Fatal(err)
	}
}

// A Pod the scheduler cannot place (a missing claim, no node with room) has no container status at all; it fails once it
// waited PendingTimeout, with the scheduler's reason, instead of waiting until the step's own deadline.
func TestKubernetesFailsAPodThatIsNeverScheduled(t *testing.T) {
	k, kl := newEngine(t)
	kl.unschedulable = `0/1 nodes are available: persistentvolumeclaim "runs" not found.`
	start := time.Now()
	_, err := k.Run(context.Background(), stepContainer(t, k, kl.root), nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Unschedulable") || !strings.Contains(err.Error(), `persistentvolumeclaim "runs" not found`) {
		t.Fatalf("%v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatalf("waited %s", time.Since(start))
	}
	if pods, _ := kl.client.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("the pod is left")
	}
}

// Standard output and error given as one writer reach it whole, as with os/exec's Cmd: at most one copy writes into it
// at a time, so a writer that is not safe for concurrent use, such as a bytes.Buffer, loses nothing.
func TestKubernetesWritesBothStreamsIntoOneWriterWhole(t *testing.T) {
	k, kl := newEngine(t)
	kl.behave = func(_ *core.Pod, _ io.Reader, stdout, stderr io.Writer) int {
		for range 200 {
			_, _ = io.WriteString(stdout, "o")
			_, _ = io.WriteString(stderr, "e")
		}
		return 0
	}
	for i := range 20 {
		c := stepContainer(t, k, kl.root)
		c.Name = fmt.Sprintf("step-%d", i)
		var both bytes.Buffer
		if code, err := k.Run(context.Background(), c, nil, &both, &both); err != nil || code != 0 {
			t.Fatalf("run %d: exit %d %v", i, code, err)
		}
		if strings.Count(both.String(), "o") != 200 || strings.Count(both.String(), "e") != 200 {
			t.Fatalf("run %d: %d bytes: %q", i, both.Len(), both.String())
		}
	}
}

// A Pod of the network "none" or of an internal network starts with the isolation gate: this program's
// engine-isolated in the step's image, as restricted as the step, trying the API server's Service and the kubelet on
// its node by address; a Pod of an open network has none.
func TestKubernetesHoldsAStepOfARestrictedNetworkBehindItsIsolationGate(t *testing.T) {
	k, kl := newEngine(t)
	ctx := context.Background()
	if err := k.CreateNetwork(ctx, "lab", true); err != nil {
		t.Fatal(err)
	}
	if err := k.CreateNetwork(ctx, "open", false); err != nil {
		t.Fatal(err)
	}
	for _, network := range []string{"none", "lab", "open", ""} {
		c := stepContainer(t, k, kl.root)
		c.Name, c.Network = "step-"+cmpOr(network, "default"), network
		if code, err := k.Run(ctx, c, nil, io.Discard, io.Discard); err != nil || code != 0 {
			t.Fatalf("network %q: exit %d %v", network, code, err)
		}
	}
	pods := kl.pods()
	if len(pods) != 4 {
		t.Fatalf("%d pods", len(pods))
	}
	for i, pod := range pods[:2] {
		inits := pod.Spec.InitContainers
		if len(inits) != 1 {
			t.Fatalf("pod %d: init containers %+v", i, inits)
		}
		gate, step := inits[0], pod.Spec.Containers[0]
		if gate.Image != step.Image || !slices.Equal(gate.Command[1:], []string{"engine-isolated", "--kubernetes-service", "--node-port", "10250", "--timeout", "2m0s"}) ||
			gate.Command[0] != step.Command[0] {
			t.Fatalf("pod %d: gate %+v", i, gate)
		}
		if len(gate.Env) != 1 || gate.Env[0].ValueFrom == nil || gate.Env[0].ValueFrom.FieldRef == nil || gate.Env[0].ValueFrom.FieldRef.FieldPath != "status.hostIP" {
			t.Fatalf("pod %d: gate env %+v", i, gate.Env)
		}
		s := gate.SecurityContext
		if s == nil || s.AllowPrivilegeEscalation == nil || *s.AllowPrivilegeEscalation || !slices.Equal(s.Capabilities.Drop, []core.Capability{"ALL"}) ||
			s.ReadOnlyRootFilesystem == nil || !*s.ReadOnlyRootFilesystem || len(gate.VolumeMounts) != 1 || !gate.VolumeMounts[0].ReadOnly {
			t.Fatalf("pod %d: gate security %+v, mounts %+v", i, s, gate.VolumeMounts)
		}
		// the step's image holds no yoink: the gate runs this program from the claim, as the step's own wrapper does
		wrapper := slices.IndexFunc(step.VolumeMounts, func(m core.VolumeMount) bool { return m.MountPath == gate.Command[0] })
		if wrapper < 0 || !reflect.DeepEqual(gate.VolumeMounts[0], step.VolumeMounts[wrapper]) || gate.VolumeMounts[0].Name != "claim" ||
			!strings.HasPrefix(gate.VolumeMounts[0].SubPath, ".yoink-engine/staged/") {
			t.Fatalf("pod %d: the gate's program %+v, the step's mounts %+v", i, gate.VolumeMounts, step.VolumeMounts)
		}
	}
	for i, pod := range pods[2:] {
		if len(pod.Spec.InitContainers) != 0 {
			t.Fatalf("pod %d of an open network: init containers %+v", i+2, pod.Spec.InitContainers)
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// A step whose network never isolates it does not start: the run fails with the gate's reason and leaves no Pod.
func TestKubernetesFailsAStepWhoseNetworkNeverIsolatesIt(t *testing.T) {
	k, kl := newEngine(t)
	kl.isolationFails = "the network did not isolate the Pod within 2m0s: 10.43.0.1:443 still answers"
	started := false
	kl.behave = func(*core.Pod, io.Reader, io.Writer, io.Writer) int {
		started = true
		return 0
	}
	_, err := k.Run(context.Background(), stepContainer(t, k, kl.root), nil, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), kl.isolationFails) || started {
		t.Fatalf("%v, started %v", err, started)
	}
	if pods, _ := kl.client.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{}); len(pods.Items) != 0 {
		t.Fatal("the pod is left")
	}
}
