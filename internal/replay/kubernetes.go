package replay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// KubernetesOptions are where and as whom the Kubernetes engine runs its containers.
type KubernetesOptions struct {
	// Namespace is the namespace of the Pods, their Secrets, Services and NetworkPolicies.
	Namespace string
	// Claim is the PersistentVolumeClaim that holds every directory a container mounts, and Root the directory at which
	// this program sees the claim's root: a mount's source below Root becomes a subPath of the claim.
	Claim, Root string
	// Node is the node the Pods run on, the one that holds the claim's volume (and this program's Pod); empty: any.
	Node string
	// User and Group are the identity every container runs as: the owner of the claim's files, as docker's containers
	// run as the workstation's user.
	User, Group int64
	// PendingTimeout bounds how long a container may wait for its image or its start once the kubelet reports a
	// reason (default five minutes); Poll is how often the engine reads a Pod's state (default one second).
	PendingTimeout, Poll time.Duration
}

// Kubernetes is an Engine that runs each container as a Pod of a namespace, for a program that runs in a Pod itself and
// has no container engine: every container under Pod Security "restricted" (no privilege, every capability dropped but
// the container's own, RuntimeDefault seccomp, a non-root user), its directories as subPaths of one PersistentVolumeClaim
// that this program mounts too, its images pulled by the kubelet from their registry.
//
//   - Run wraps the container's entrypoint in this program's `engine-exec`, which connects its standard streams to named
//     pipes in the claim, so standard input, output and error stream as they do with podman; the Pod's terminated
//     state is the exit code.
//   - A container that joins another (Join) becomes a further container of that one's Pod, which is created once the
//     engine is next asked about it; its network namespace is the Pod's.
//   - A network is a NetworkPolicy over the Pods that join it, an alias a headless Service of the alias's name, and the
//     network "none" a policy that lets nothing in or out. A Pod of the network "none" or of an internal network starts
//     with an init container that ends only once the network isolates it (EngineIsolated). "host" is the namespace's ordinary Pod network, since a
//     restricted Pod never shares its node's.
//   - Secrets reach a container's environment from a Secret of its Pod, never through the Pod's spec.
type Kubernetes struct {
	o      KubernetesOptions
	client kubernetes.Interface
	// Execute runs argv in a container of a Pod and returns its exit code; by default through the API server's exec.
	Execute func(ctx context.Context, pod, container string, argv []string) (int, error)

	mu sync.Mutex
	// pods are the Pods of started containers by Pod name, and owner names each container's Pod
	pods  map[string]*kubePod
	owner map[string]string
	// staged are the files outside the claim already copied into it, by source path
	staged map[string]string
	// internal are the networks made internal (CreateNetwork), whose Pods reach nothing outside them
	internal map[string]bool
}

// kubePod is a started container's Pod, created on the first request that needs it.
type kubePod struct {
	pod     *core.Pod
	secret  map[string][]byte
	aliases []string
	// network is the network of its first container, as the engine was given it
	network string
	created bool
}

const (
	engineLabel  = "yoink-backup.org/engine-pod"
	networkLabel = "yoink-backup.org/engine-network"
	managedBy    = "app.kubernetes.io/managed-by"
	claimVolume  = "claim"
	// engineDir is the claim's directory of the engine's own files: the staged files and the runs' named pipes
	engineDir = ".yoink-engine"
	// wrapperPath is where a run's container finds this program
	wrapperPath = "/.yoink-engine/yoink"
	ioPath      = "/.yoink-engine/io"
	noNetwork   = "none"
)

// NewKubernetes is the engine with the API server's client; config, when set, is the client's configuration, which
// the exec of a running container needs.
func NewKubernetes(client kubernetes.Interface, config *rest.Config, o KubernetesOptions) (*Kubernetes, error) {
	switch {
	case o.Namespace == "":
		return nil, errors.New("the kubernetes engine needs the namespace its Pods run in")
	case o.Claim == "" || !filepath.IsAbs(o.Root):
		return nil, errors.New("the kubernetes engine needs the PersistentVolumeClaim of the run's directories and the absolute path this program mounts it at")
	case o.User <= 0 || o.Group <= 0:
		return nil, errors.New("the kubernetes engine runs containers as a user and group other than root")
	}
	if o.PendingTimeout <= 0 {
		o.PendingTimeout = 5 * time.Minute
	}
	if o.Poll <= 0 {
		o.Poll = time.Second
	}
	o.Root = filepath.Clean(o.Root)
	k := &Kubernetes{o: o, client: client, pods: map[string]*kubePod{}, owner: map[string]string{}, staged: map[string]string{}, internal: map[string]bool{}}
	k.Execute = func(ctx context.Context, pod, container string, argv []string) (int, error) {
		return k.apiExec(ctx, config, pod, container, argv)
	}
	return k, nil
}

// Pull implements Engine: the kubelet pulls the image by its digest when the Pod starts, and a Pod whose image cannot
// be pulled fails the container.
func (k *Kubernetes) Pull(context.Context, string) error { return nil }

// Load implements Engine: a Pod's image comes from its registry, never from an archive.
func (k *Kubernetes) Load(context.Context, string, string, string) (string, error) {
	return "", errors.New("the kubernetes engine runs images from their registries only: give no recovery bundle")
}

// CreateNetwork implements Engine: a NetworkPolicy that lets the network's Pods reach each other and look up names,
// and, unless the network is internal, reach anything else.
func (k *Kubernetes) CreateNetwork(ctx context.Context, name string, internal bool) error {
	selector := metav1.LabelSelector{MatchLabels: map[string]string{networkLabel: labelValue(name)}}
	peers := []networking.NetworkPolicyPeer{{PodSelector: &selector}}
	dns := []networking.NetworkPolicyPort{{Protocol: ptr(core.ProtocolUDP), Port: ptr(intstr.FromInt32(53))}, {Protocol: ptr(core.ProtocolTCP), Port: ptr(intstr.FromInt32(53))}}
	egress := []networking.NetworkPolicyEgressRule{{To: peers}, {Ports: dns}}
	if !internal {
		egress = append(egress, networking.NetworkPolicyEgressRule{})
	}
	policy := &networking.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: networkPolicyName(name), Namespace: k.o.Namespace, Labels: map[string]string{managedBy: "yoink"}},
		Spec: networking.NetworkPolicySpec{
			PodSelector: selector, PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress},
			Ingress: []networking.NetworkPolicyIngressRule{{From: peers}}, Egress: egress,
		},
	}
	if _, err := k.client.NetworkingV1().NetworkPolicies(k.o.Namespace).Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		return err
	}
	if internal {
		k.mu.Lock()
		k.internal[name] = true
		k.mu.Unlock()
	}
	return nil
}

// RemoveNetwork implements Engine.
func (k *Kubernetes) RemoveNetwork(ctx context.Context, name string) error {
	k.mu.Lock()
	delete(k.internal, name)
	k.mu.Unlock()
	err := k.client.NetworkingV1().NetworkPolicies(k.o.Namespace).Delete(ctx, networkPolicyName(name), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// isolate makes sure the policy of the network "none" exists: it selects its Pods and lets nothing in or out.
func (k *Kubernetes) isolate(ctx context.Context) error {
	policy := &networking.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: networkPolicyName(noNetwork), Namespace: k.o.Namespace, Labels: map[string]string{managedBy: "yoink"}},
		Spec: networking.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{networkLabel: noNetwork}},
			PolicyTypes: []networking.PolicyType{networking.PolicyTypeIngress, networking.PolicyTypeEgress},
		},
	}
	_, err := k.client.NetworkingV1().NetworkPolicies(k.o.Namespace).Create(ctx, policy, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// Run implements Engine: the container runs as a Pod of its own, its standard streams through named pipes in the
// claim, and the Pod is deleted when it ends, also when ctx ends first.
func (k *Kubernetes) Run(ctx context.Context, c Container, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	if c.Join != "" || c.Alias != "" || len(c.Publish) > 0 {
		return 0, errors.New("the kubernetes engine runs a container to its end only on its own, without alias or published ports")
	}
	if c.Entrypoint == "" {
		return 0, errors.New("the kubernetes engine runs a container to its end only with its entrypoint named")
	}
	name := podName(c.Name)
	k.deletePod(name)
	dir, err := os.MkdirTemp(filepath.Join(k.o.Root, engineDir), "io-")
	if err != nil {
		if err = os.MkdirAll(filepath.Join(k.o.Root, engineDir), 0o700); err == nil {
			dir, err = os.MkdirTemp(filepath.Join(k.o.Root, engineDir), "io-")
		}
		if err != nil {
			return 0, err
		}
	}
	defer os.RemoveAll(dir)
	wrapper, err := k.stageFile(executable())
	if err != nil {
		return 0, fmt.Errorf("this program for the container: %w", err)
	}
	streams, err := openStreams(dir, stdin != nil)
	if err != nil {
		return 0, err
	}
	defer streams.close()
	command := []string{wrapperPath, "engine-exec", "--stdout", ioPath + "/stdout", "--stderr", ioPath + "/stderr"}
	if stdin != nil {
		command = append(command, "--stdin", ioPath+"/stdin")
	}
	command = append(append(command, "--", c.Entrypoint), c.Args...)
	p := k.newPod(name, c)
	container, err := k.container(c, p)
	if err != nil {
		return 0, err
	}
	rel, _ := filepath.Rel(k.o.Root, dir)
	container.Command, container.Args = command, nil
	container.VolumeMounts = append(container.VolumeMounts,
		core.VolumeMount{Name: claimVolume, MountPath: wrapperPath, SubPath: wrapper, ReadOnly: true},
		core.VolumeMount{Name: claimVolume, MountPath: ioPath, SubPath: filepath.ToSlash(rel)})
	p.pod.Spec.Containers = append(p.pod.Spec.Containers, container)
	defer k.deletePod(name)
	if err := k.create(ctx, p); err != nil {
		return 0, err
	}
	copied := streams.copy(stdin, stdout, stderr)
	code, err := k.wait(ctx, name, container.Name)
	streams.end()
	if err != nil {
		return 0, err
	}
	if err := <-copied; err != nil {
		return code, err
	}
	return code, nil
}

// wait reads the Pod's state until its container ended and returns its exit code; an error when ctx ends first or
// the container waits too long for its image or start.
func (k *Kubernetes) wait(ctx context.Context, name, container string) (int, error) {
	var since time.Time
	for {
		pod, err := k.client.CoreV1().Pods(k.o.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("pod %s: %w", name, err)
		}
		if why := isolationFailure(pod); why != "" {
			return 0, fmt.Errorf("pod %s did not start: %s", name, why)
		}
		for _, s := range pod.Status.ContainerStatuses {
			if s.Name != container {
				continue
			}
			if t := s.State.Terminated; t != nil {
				return int(t.ExitCode), nil
			}
			if w := s.State.Waiting; w != nil && w.Reason != "" && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
				if since.IsZero() {
					since = time.Now()
				}
				if time.Since(since) > k.o.PendingTimeout {
					return 0, fmt.Errorf("pod %s did not start within %s: %s: %s", name, k.o.PendingTimeout, w.Reason, w.Message)
				}
			} else {
				since = time.Time{}
			}
		}
		// a Pod the scheduler cannot place has no container status: its PodScheduled condition says why
		if reason, message, ok := unscheduled(pod); ok {
			if since.IsZero() {
				since = time.Now()
			}
			if time.Since(since) > k.o.PendingTimeout {
				return 0, fmt.Errorf("pod %s was not scheduled within %s: %s: %s", name, k.o.PendingTimeout, reason, message)
			}
		}
		if pod.Status.Phase == core.PodFailed && len(pod.Status.ContainerStatuses) == 0 {
			return 0, fmt.Errorf("pod %s failed: %s %s", name, pod.Status.Reason, pod.Status.Message)
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(k.o.Poll):
		}
	}
}

// unscheduled tells whether the scheduler reported the Pod unschedulable, with its reason and message.
func unscheduled(pod *core.Pod) (string, string, bool) {
	for _, c := range pod.Status.Conditions {
		if c.Type == core.PodScheduled && c.Status == core.ConditionFalse && c.Reason != "" {
			return c.Reason, c.Message, true
		}
	}
	return "", "", false
}

// Start implements Engine: a container without Join becomes a Pod, one with Join a further container of that one's
// Pod; the Pod is created once the engine is next asked about any of its containers.
func (k *Kubernetes) Start(_ context.Context, c Container) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(c.Publish) > 0 {
		return errors.New("the kubernetes engine publishes no ports")
	}
	if c.Join != "" {
		name, ok := k.owner[c.Join]
		p := k.pods[name]
		if !ok || p == nil || p.created {
			return fmt.Errorf("container %s joins %s, which is no container started just before it", c.Name, c.Join)
		}
		container, err := k.container(c, p)
		if err != nil {
			return err
		}
		p.pod.Spec.Containers = append(p.pod.Spec.Containers, container)
		k.owner[c.Name] = name
		return nil
	}
	name := podName(c.Name)
	p := k.newPod(name, c)
	container, err := k.container(c, p)
	if err != nil {
		return err
	}
	p.pod.Spec.Containers = append(p.pod.Spec.Containers, container)
	if c.Alias != "" {
		p.aliases = append(p.aliases, c.Alias)
	}
	k.pods[name] = p
	k.owner[c.Name] = name
	return nil
}

// created is the Pod of the container, created now if it is not yet; its first container's name.
func (k *Kubernetes) created(ctx context.Context, container string) (string, string, error) {
	k.mu.Lock()
	name, ok := k.owner[container]
	p := k.pods[name]
	k.mu.Unlock()
	if !ok || p == nil {
		return "", "", fmt.Errorf("no container %s was started", container)
	}
	if !p.created {
		if err := k.create(ctx, p); err != nil {
			return "", "", err
		}
	}
	for _, c := range p.pod.Spec.Containers {
		if c.Name == containerName(container) {
			return name, c.Name, nil
		}
	}
	return name, p.pod.Spec.Containers[0].Name, nil
}

// Exec implements Engine.
func (k *Kubernetes) Exec(ctx context.Context, name string, argv []string) (int, error) {
	pod, container, err := k.created(ctx, name)
	if err != nil {
		return 0, err
	}
	return k.Execute(ctx, pod, container, argv)
}

// apiExec runs argv in the container through the API server's exec and returns its exit code.
func (k *Kubernetes) apiExec(ctx context.Context, config *rest.Config, pod, container string, argv []string) (int, error) {
	if config == nil {
		return 0, errors.New("the kubernetes engine has no client configuration for an exec")
	}
	req := k.client.CoreV1().RESTClient().Post().Resource("pods").Namespace(k.o.Namespace).Name(pod).SubResource("exec").
		VersionedParams(&core.PodExecOptions{Container: container, Command: argv, Stdout: true, Stderr: true}, scheme.ParameterCodec)
	exec, err := remotecommand.NewWebSocketExecutor(config, "GET", req.URL().String())
	if err != nil {
		return 0, err
	}
	err = exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: io.Discard, Stderr: io.Discard})
	var exit utilexec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitStatus(), nil
	}
	return 0, err
}

// Running implements Engine.
func (k *Kubernetes) Running(ctx context.Context, name string) (bool, error) {
	pod, container, err := k.created(ctx, name)
	if err != nil {
		return false, err
	}
	p, err := k.client.CoreV1().Pods(k.o.Namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if why := isolationFailure(p); why != "" {
		return false, fmt.Errorf("pod %s did not start: %s", pod, why)
	}
	for _, s := range p.Status.ContainerStatuses {
		if s.Name == container {
			return s.State.Running != nil, nil
		}
	}
	return false, nil
}

// Logs implements Engine.
func (k *Kubernetes) Logs(ctx context.Context, name string) string {
	pod, container, err := k.created(ctx, name)
	if err != nil {
		return err.Error()
	}
	raw, err := k.client.CoreV1().Pods(k.o.Namespace).GetLogs(pod, &core.PodLogOptions{Container: container}).DoRaw(ctx)
	if err != nil {
		return err.Error()
	}
	return string(raw)
}

// Remove implements Engine: a Pod's first container removes the Pod with its Secret and aliases; a further container
// goes with its Pod.
func (k *Kubernetes) Remove(_ context.Context, name string) error {
	k.mu.Lock()
	pod, ok := k.owner[name]
	p := k.pods[pod]
	delete(k.owner, name)
	first := ok && p != nil && p.pod.Spec.Containers[0].Name == containerName(name)
	if first {
		delete(k.pods, pod)
		for c, owner := range k.owner {
			if owner == pod {
				delete(k.owner, c)
			}
		}
	}
	k.mu.Unlock()
	if !first {
		return nil
	}
	if p.created {
		k.deletePod(pod)
		for _, a := range p.aliases {
			k.deleteObject(func(ctx context.Context) error {
				return k.client.CoreV1().Services(k.o.Namespace).Delete(ctx, serviceName(a), metav1.DeleteOptions{})
			})
		}
	}
	return nil
}

// newPod is a Pod of the name for the container c, still without containers: the claim, restricted, on the claim's
// node, never restarted, on c's network.
func (k *Kubernetes) newPod(name string, c Container) *kubePod {
	no := false
	yes := true
	pod := &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.o.Namespace, Labels: map[string]string{managedBy: "yoink", engineLabel: name}},
		Spec: core.PodSpec{
			RestartPolicy: core.RestartPolicyNever, AutomountServiceAccountToken: &no, EnableServiceLinks: &no,
			SecurityContext: &core.PodSecurityContext{
				RunAsNonRoot: &yes, RunAsUser: ptr(k.o.User), RunAsGroup: ptr(k.o.Group),
				SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
			},
			Volumes: []core.Volume{{Name: claimVolume, VolumeSource: core.VolumeSource{PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: k.o.Claim}}}},
		},
	}
	if k.o.Node != "" {
		pod.Spec.Affinity = &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &core.NodeSelector{
			NodeSelectorTerms: []core.NodeSelectorTerm{{MatchFields: []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{k.o.Node}}}}},
		}}}
	}
	switch c.Network {
	case "", "host":
	case noNetwork:
		pod.Labels[networkLabel] = noNetwork
	default:
		pod.Labels[networkLabel] = labelValue(c.Network)
	}
	return &kubePod{pod: pod, secret: map[string][]byte{}, network: c.Network}
}

// container is the Pod's container of c: its image, entrypoint, arguments and working directory, its mounts as
// subPaths of the claim and its tmpfs as memory volumes of the Pod, restricted, its secrets from the Pod's Secret.
func (k *Kubernetes) container(c Container, p *kubePod) (core.Container, error) {
	spec := &p.pod.Spec
	no := false
	name := containerName(c.Name)
	out := core.Container{Name: name, Image: c.Image, Args: slices.Clone(c.Args), WorkingDir: c.Workdir}
	if c.Entrypoint != "" {
		out.Command = []string{c.Entrypoint}
	}
	security := &core.SecurityContext{AllowPrivilegeEscalation: &no, Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}}}
	if s := c.Security; s != nil {
		security.ReadOnlyRootFilesystem = s.ReadOnlyRootFilesystem
		if s.Capabilities != nil {
			security.Capabilities.Add = slices.Clone(s.Capabilities.Add)
		}
	}
	out.SecurityContext = security
	for _, m := range c.Mounts {
		sub, err := k.subPath(m)
		if err != nil {
			return out, fmt.Errorf("container %s: %w", c.Name, err)
		}
		out.VolumeMounts = append(out.VolumeMounts, core.VolumeMount{Name: claimVolume, MountPath: m.Target, SubPath: sub, ReadOnly: m.ReadOnly})
	}
	for i, t := range c.Tmpfs {
		volume := fmt.Sprintf("tmpfs-%d-%d", len(spec.Containers), i)
		spec.Volumes = append(spec.Volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{Medium: core.StorageMediumMemory}}})
		out.VolumeMounts = append(out.VolumeMounts, core.VolumeMount{Name: volume, MountPath: t})
	}
	for _, key := range slices.Sorted(maps.Keys(c.Secrets)) {
		out.Env = append(out.Env, core.EnvVar{Name: key, ValueFrom: &core.EnvVarSource{SecretKeyRef: &core.SecretKeySelector{
			LocalObjectReference: core.LocalObjectReference{Name: p.pod.Name + "-env"}, Key: secretKey(name, key),
		}}})
		p.secret[secretKey(name, key)] = []byte(c.Secrets[key])
	}
	return out, nil
}

// subPath is the claim's subPath of the mount's source: below Root as it is, a read-only file outside it copied into
// the claim; anything else outside the claim is refused.
func (k *Kubernetes) subPath(m Mount) (string, error) {
	src, err := filepath.Abs(m.Source)
	if err != nil {
		return "", err
	}
	if rel, err := filepath.Rel(k.o.Root, src); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		if rel == "." {
			return "", nil
		}
		return filepath.ToSlash(rel), nil
	}
	info, err := os.Stat(src)
	if err != nil || !m.ReadOnly || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s lies outside the claim's directory %s, and only a read-only file is copied into it", m.Source, k.o.Root)
	}
	return k.stageFile(src)
}

// stageFile copies a file into the claim's engine directory once and returns its subPath.
func (k *Kubernetes) stageFile(src string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if sub, ok := k.staged[src]; ok {
		return sub, nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	sub := engineDir + "/staged/" + hex.EncodeToString(sum[:8]) + "-" + filepath.Base(src)
	path := filepath.Join(k.o.Root, filepath.FromSlash(sub))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err != nil {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, data, 0o500); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, path); err != nil {
			return "", err
		}
	}
	k.staged[src] = sub
	return sub, nil
}

// create creates the Pod's Secret, the policy of its network, the Pod and its aliases, and marks it created; the
// Secret belongs to the Pod, so it goes with it.
func (k *Kubernetes) create(ctx context.Context, p *kubePod) error {
	pod := p.pod
	if p.network == noNetwork {
		if err := k.isolate(ctx); err != nil {
			return err
		}
	}
	k.mu.Lock()
	restricted := p.network == noNetwork || k.internal[p.network]
	k.mu.Unlock()
	if restricted && len(pod.Spec.InitContainers) == 0 {
		wrapper, err := k.stageFile(executable())
		if err != nil {
			return fmt.Errorf("this program for the isolation gate: %w", err)
		}
		pod.Spec.InitContainers = []core.Container{isolationGateContainer(pod.Spec.Containers[0], wrapper)}
	}
	if len(p.secret) > 0 {
		secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: pod.Name + "-env", Namespace: k.o.Namespace, Labels: map[string]string{managedBy: "yoink"}}, Data: p.secret}
		k.deleteObject(func(ctx context.Context) error {
			return k.client.CoreV1().Secrets(k.o.Namespace).Delete(ctx, secret.Name, metav1.DeleteOptions{})
		})
		if _, err := k.client.CoreV1().Secrets(k.o.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("the environment of pod %s: %w", pod.Name, err)
		}
	}
	created, err := k.client.CoreV1().Pods(k.o.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		k.deleteSecret(pod.Name)
		return fmt.Errorf("pod %s: %w", pod.Name, err)
	}
	p.created = true
	if len(p.secret) > 0 {
		owner := metav1.OwnerReference{APIVersion: "v1", Kind: "Pod", Name: created.Name, UID: created.UID}
		if secret, err := k.client.CoreV1().Secrets(k.o.Namespace).Get(ctx, pod.Name+"-env", metav1.GetOptions{}); err == nil {
			secret.OwnerReferences = []metav1.OwnerReference{owner}
			_, _ = k.client.CoreV1().Secrets(k.o.Namespace).Update(ctx, secret, metav1.UpdateOptions{})
		}
	}
	for _, a := range p.aliases {
		svc := &core.Service{
			ObjectMeta: metav1.ObjectMeta{Name: serviceName(a), Namespace: k.o.Namespace, Labels: map[string]string{managedBy: "yoink"}},
			Spec:       core.ServiceSpec{ClusterIP: core.ClusterIPNone, Selector: map[string]string{engineLabel: pod.Name}},
		}
		if _, err := k.client.CoreV1().Services(k.o.Namespace).Create(ctx, svc, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("the alias %s of pod %s: %w", a, pod.Name, err)
		}
	}
	return nil
}

// deleteTimeout bounds the deletion of a Pod and its objects, which runs after the caller's context may have ended.
const deleteTimeout = time.Minute

// deletePod deletes the Pod and its Secret, if they exist, and waits until the Pod is gone, so a Pod of the same name
// can be created again.
func (k *Kubernetes) deletePod(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	defer cancel()
	grace := int64(0)
	err := k.client.CoreV1().Pods(k.o.Namespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
	k.deleteSecret(name)
	if apierrors.IsNotFound(err) {
		return
	}
	for ctx.Err() == nil {
		if _, err := k.client.CoreV1().Pods(k.o.Namespace).Get(ctx, name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(k.o.Poll):
		}
	}
}

func (k *Kubernetes) deleteSecret(pod string) {
	k.deleteObject(func(ctx context.Context) error {
		return k.client.CoreV1().Secrets(k.o.Namespace).Delete(ctx, pod+"-env", metav1.DeleteOptions{})
	})
}

func (k *Kubernetes) deleteObject(del func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), deleteTimeout)
	defer cancel()
	_ = del(ctx)
}

// secretKey is a container's key of an environment variable in its Pod's Secret.
func secretKey(container, env string) string { return container + "." + env }

var unsafeLabel = regexp.MustCompile(`[^a-z0-9-]+`)

// dnsName is a lower-case DNS label of at most n characters: the name with every other character a dash, cut with a
// hash of the whole name when it is longer.
func dnsName(name string, n int) string {
	s := strings.Trim(unsafeLabel.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if s == "" {
		s = "x"
	}
	if len(s) <= n && s == strings.ToLower(name) {
		return s
	}
	sum := sha256.Sum256([]byte(name))
	tail := "-" + hex.EncodeToString(sum[:4])
	if len(s) > n-len(tail) {
		s = strings.TrimRight(s[:n-len(tail)], "-")
	}
	return s + tail
}

func podName(name string) string       { return dnsName(name, 63) }
func containerName(name string) string { return dnsName(name, 63) }
func serviceName(alias string) string  { return dnsName(alias, 63) }
func labelValue(name string) string    { return dnsName(name, 63) }
func networkPolicyName(name string) string {
	return dnsName("yoink-network-"+name, 63)
}

func ptr[T any](v T) *T { return &v }

// executable is this program's file, which a run's container runs as its wrapper; tests replace it.
var executable = func() string {
	path, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	return path
}

// The environment variables the Kubernetes engine reads in KubernetesFromEnvironment.
const (
	EnvNamespace = "YOINK_ENGINE_NAMESPACE"
	EnvClaim     = "YOINK_ENGINE_CLAIM"
	EnvRoot      = "YOINK_ENGINE_ROOT"
	EnvNode      = "YOINK_ENGINE_NODE"
)

// KubernetesFromEnvironment is the Kubernetes engine of a program that runs in a Pod: the API server of its service
// account (or of KUBECONFIG), the namespace YOINK_ENGINE_NAMESPACE names (else its own), the claim and the path it
// mounts it at YOINK_ENGINE_CLAIM and YOINK_ENGINE_ROOT name, the node YOINK_ENGINE_NODE names (the Pod's, from the
// downward API), and this program's own user and group.
func KubernetesFromEnvironment(getenv func(string) string) (*Kubernetes, error) {
	loaded := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{})
	config, err := loaded.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("the kubernetes engine's API server: %w", err)
	}
	namespace := getenv(EnvNamespace)
	if namespace == "" {
		if namespace, _, err = loaded.Namespace(); err != nil {
			return nil, fmt.Errorf("the kubernetes engine's namespace: %w", err)
		}
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return NewKubernetes(client, config, KubernetesOptions{
		Namespace: namespace, Claim: getenv(EnvClaim), Root: getenv(EnvRoot), Node: getenv(EnvNode),
		User: int64(os.Getuid()), Group: int64(os.Getgid()),
	})
}
