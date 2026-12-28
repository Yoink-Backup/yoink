package replay

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	core "k8s.io/api/core/v1"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// The isolation gate of a restricted network (the network "none" and an internal network): a NetworkPolicy takes effect
// when the cluster's network plugin has programmed it for the Pod, which may be after the Pod's containers started. So a
// Pod of a restricted network starts with the init container isolationGate, this program's `engine-isolated`, which
// tries addresses that every Pod of an unrestricted network reaches, by address so that no failed name lookup passes for
// isolation: the API server's Service and the kubelet on the Pod's node. Neither is a Pod of any network nor port 53,
// the only destinations an internal network lets its Pods reach (CreateNetwork), so both are what the network "none"
// and an internal network must keep out alike. It ends once none of them answers and fails when one still answers after
// the timeout; the step's own containers start only after it ended. It runs this program as the step's wrapper does,
// from the engine's directory of the claim (stageFile), so the step's image need not hold it.

const (
	isolationGate = "isolation-gate"
	// kubeletPort is the port of the kubelet on every node, which a Pod reaches by its node's address unless a policy
	// stops it
	kubeletPort = "10250"
	// hostIPEnv is the gate's variable of its node's address, from the Pod's status
	hostIPEnv = "YOINK_NODE_IP"
	// isolationTimeout bounds how long the gate waits for the network's policy to take effect
	isolationTimeout = 2 * time.Minute
)

// isolationGateContainer is the init container that holds the Pod's containers back until its network isolates it:
// this program in the first container's image, as restricted as that container, with the node's address.
func isolationGateContainer(first core.Container, wrapper string) core.Container {
	security := first.SecurityContext.DeepCopy()
	security.ReadOnlyRootFilesystem = ptr(true)
	return core.Container{
		Name: isolationGate, Image: first.Image,
		Command:                  []string{wrapperPath, "engine-isolated", "--kubernetes-service", "--node-port", kubeletPort, "--timeout", isolationTimeout.String()},
		Env:                      []core.EnvVar{{Name: hostIPEnv, ValueFrom: &core.EnvVarSource{FieldRef: &core.ObjectFieldSelector{FieldPath: "status.hostIP"}}}},
		VolumeMounts:             []core.VolumeMount{{Name: claimVolume, MountPath: wrapperPath, SubPath: wrapper, ReadOnly: true}},
		SecurityContext:          security,
		TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
	}
}

// EngineIsolated is the command `engine-isolated` of the Kubernetes engine's isolation gate: it ends with 0 once
// none of the addresses answers a connection (refused, unreachable or timed out), and with 1 when one still answers
// after --timeout, naming it on standard error and in the termination message.
func EngineIsolated(args []string) int {
	fs := flagset.New("engine-isolated", flag.ContinueOnError)
	var addresses multiFlag
	fs.Var(&addresses, "address", "<host>:<port> that the Pod must not reach (repeatable)")
	service := fs.Bool("kubernetes-service", false, "also the API server's Service, from KUBERNETES_SERVICE_HOST and KUBERNETES_SERVICE_PORT")
	nodePort := fs.String("node-port", "", "also this port of the Pod's node, whose address is "+hostIPEnv)
	timeout := fs.Duration("timeout", isolationTimeout, "how long to wait for the isolation")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		terminal.Fail(os.Stderr, fmt.Errorf("engine-isolated: %w", err))
		return 2
	}
	if *service {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" || port == "" {
			return isolationFailed("the API server's Service is not in the environment (KUBERNETES_SERVICE_HOST, KUBERNETES_SERVICE_PORT)")
		}
		addresses = append(addresses, net.JoinHostPort(host, port))
	}
	if *nodePort != "" {
		host := os.Getenv(hostIPEnv)
		if host == "" {
			return isolationFailed("the node's address is not in the environment (" + hostIPEnv + ")")
		}
		addresses = append(addresses, net.JoinHostPort(host, *nodePort))
	}
	if len(addresses) == 0 {
		return isolationFailed("no address to try")
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if answered := waitIsolated(ctx, addresses, time.Second, 500*time.Millisecond); answered != "" {
		return isolationFailed(fmt.Sprintf("the network did not isolate the Pod within %s: %s still answers", *timeout, answered))
	}
	return 0
}

// waitIsolated tries every address, each within dial, until none answers or ctx ends, then returns "" or the address
// that answered last. Only a round whose every dial had its whole time before ctx ends counts: a connection that ctx's
// end stopped proves nothing, so a round cut short by ctx fails closed, with the address answered last or else the
// first. A dial starts only with its whole time left, since a dial's own deadline may fire before ctx reports its end.
func waitIsolated(ctx context.Context, addresses []string, dial, pause time.Duration) string {
	var dialer net.Dialer
	last := addresses[0]
	for {
		answered := ""
		for _, a := range addresses {
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < dial {
				return cmp.Or(answered, last)
			}
			c, cancel := context.WithTimeout(ctx, dial)
			conn, err := dialer.DialContext(c, "tcp", a)
			cancel()
			if err == nil {
				_ = conn.Close()
				answered = a
				break
			}
		}
		if ctx.Err() != nil {
			return cmp.Or(answered, last)
		}
		if answered == "" {
			return ""
		}
		last = answered
		select {
		case <-ctx.Done():
			return last
		case <-time.After(pause):
		}
	}
}

// isolationFailed writes why to standard error and the termination message and returns 1.
func isolationFailed(why string) int {
	fmt.Fprintln(os.Stderr, "engine-isolated: "+why)
	if f, err := os.OpenFile("/dev/termination-log", os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		_, _ = io.WriteString(f, why)
		_ = f.Close()
	}
	return 1
}

// multiFlag is a repeatable string flag.
type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }

func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

// isolationFailure is why a Pod's isolation gate failed, "" while it did not.
func isolationFailure(pod *core.Pod) string {
	for _, s := range pod.Status.InitContainerStatuses {
		if s.Name != isolationGate {
			continue
		}
		if t := s.State.Terminated; t != nil && t.ExitCode != 0 {
			return strings.TrimSpace(cmp.Or(t.Message, t.Reason, fmt.Sprintf("exit code %d", t.ExitCode)))
		}
	}
	return ""
}
