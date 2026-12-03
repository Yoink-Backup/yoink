package coordinator

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/isolation"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// IsolationContainer is the first init container of every target service Pod: the platform's isolation check, which
// must show from inside the target that it reaches nothing before the service starts or any restore step runs.
const IsolationContainer = "isolation"

// maxAddresses bounds the addresses the check tries per name, so its report fits a termination message.
const maxAddresses = 4

// TargetIsolation is what a target's isolation check tries: the cluster's DNS servers and API servers as the
// coordinator knows them, and the endpoints its configuration names, which the coordinator resolves itself because the
// target cannot.
type TargetIsolation struct {
	// ClusterDNS and APIServers are host:port; the check also tries the target's own resolv.conf nameservers and the
	// API server its kubelet names.
	ClusterDNS, APIServers []string
	// Endpoints are what else a target must not reach; at least one is required.
	Endpoints []Endpoint
	// Resolve looks a name up; nil: the system's resolver.
	Resolve func(ctx context.Context, host string) ([]string, error)
}

// Endpoint is one thing a target must not reach: the check's name in the report (isolation.EndpointName), and the host
// and port the check tries on each of the host's addresses.
type Endpoint struct {
	Name, Host string
	Port       int
}

// The results a Restore records for its target's isolation.
const (
	IsolationPassed = "Isolated"
	IsolationFailed = "NotIsolated"
)

// RestoreIsolation is a Restore's record of its target's isolation checks: when the newest ended, the outcome once it
// is known, its plain words, and each service's checks.
type RestoreIsolation struct {
	CheckedAt *metav1.Time     `json:"checkedAt,omitempty"`
	Result    string           `json:"result,omitempty"`
	Message   string           `json:"message,omitempty"`
	Checks    []IsolationCheck `json:"checks,omitempty"`
}

// IsolationCheck is one check of one target service: its name, the address it tried and what came of it.
type IsolationCheck struct {
	Service string `json:"service"`
	Name    string `json:"name"`
	Address string `json:"address,omitempty"`
	Result  string `json:"result"`
}

// isolationContainer is the check's init container: the platform image the restore's steps run with (platformImageOf),
// the platform's security context, no volume, and the addresses resolved now.
func (r *Runner) isolationContainer(ctx context.Context, image string) (core.Container, error) {
	i := r.Isolation
	if len(i.Endpoints) == 0 {
		return core.Container{}, failure.Classed(failure.PlatformError, errors.New("the coordinator knows no endpoint for the target's isolation check"))
	}
	args := []string{"isolation-check"}
	for _, a := range i.ClusterDNS {
		args = append(args, "--dns", a)
	}
	for _, a := range i.APIServers {
		args = append(args, "--api-server", a)
	}
	for _, e := range i.Endpoints {
		addresses, err := r.resolve(ctx, e.Host)
		if err != nil {
			return core.Container{}, err
		}
		for _, a := range addresses {
			args = append(args, "--endpoint", e.Name+"="+net.JoinHostPort(a, strconv.Itoa(e.Port)))
		}
	}
	return core.Container{
		Name: IsolationContainer, Image: image, Command: []string{"/yoink"}, Args: args,
		SecurityContext: restrictedContainer(), Resources: CheckResources,
		TerminationMessagePath: core.TerminationMessagePathDefault, TerminationMessagePolicy: core.TerminationMessageReadFile,
	}, nil
}

// resolve looks host up for the check: a lookup that may succeed later is retried, one that cannot fails the run as the
// platform's own failure.
func (r *Runner) resolve(ctx context.Context, host string) ([]string, error) {
	lookup := r.Isolation.Resolve
	if lookup == nil {
		lookup = net.DefaultResolver.LookupHost
	}
	addresses, err := lookup(ctx, host)
	var dnsErr *net.DNSError
	switch {
	case errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary):
		return nil, Retryable{Err: fmt.Errorf("resolve %s for the target's isolation check: %w", host, err)}
	case err != nil:
		// %v, not %w: a *net.DNSError in the chain counts as unanswered, and transient would retry a name that does not
		// exist forever
		return nil, failure.Classed(failure.PlatformError, fmt.Errorf("resolve %s for the target's isolation check: %v", host, err))
	case len(addresses) == 0:
		return nil, failure.Classed(failure.PlatformError, fmt.Errorf("%s resolves to no address for the target's isolation check", host))
	}
	slices.Sort(addresses)
	return addresses[:min(len(addresses), maxAddresses)], nil
}

// checkIsolation reads the isolation check of one service's Pod and records it. It fails as TargetNotIsolated when the
// Pod runs no check first, when the check reached anything, found a token, exited non-zero or left no readable report,
// and when the Pod ended or became ready without its result. A check that still runs is no failure yet.
func checkIsolation(pod *core.Pod, service string, status *restoreStatus) error {
	notIsolated := func(cause error) error {
		if status.Isolation == nil {
			status.Isolation = &RestoreIsolation{}
		}
		status.Isolation.Result, status.Isolation.Message = IsolationFailed, cause.Error()
		return failure.Classed(failure.TargetNotIsolated, fmt.Errorf("recovery service %s: %w", service, cause))
	}
	if len(pod.Spec.InitContainers) == 0 || pod.Spec.InitContainers[0].Name != IsolationContainer {
		return notIsolated(errors.New("the target Pod runs no isolation check first"))
	}
	i := slices.IndexFunc(pod.Status.InitContainerStatuses, func(s core.ContainerStatus) bool { return s.Name == IsolationContainer })
	if i < 0 || pod.Status.InitContainerStatuses[i].State.Terminated == nil {
		ready := slices.ContainsFunc(pod.Status.Conditions, func(c core.PodCondition) bool { return c.Type == core.PodReady && c.Status == core.ConditionTrue })
		if ready || pod.Status.Phase == core.PodFailed || pod.Status.Phase == core.PodSucceeded {
			return notIsolated(errors.New("the target's isolation check left no result"))
		}
		return nil
	}
	ended := pod.Status.InitContainerStatuses[i].State.Terminated
	report, err := isolation.Parse(ended.Message)
	if err != nil {
		return notIsolated(fmt.Errorf("the target's isolation check left no readable result: %w", err))
	}
	recordChecks(status, service, report, ended.FinishedAt)
	switch {
	case !report.Isolated:
		return notIsolated(errors.New("target " + report.Summary()))
	case ended.ExitCode != 0:
		return notIsolated(fmt.Errorf("the target's isolation check exited %d", ended.ExitCode))
	}
	return nil
}

// recordChecks replaces one service's checks in the Restore's isolation record.
func recordChecks(status *restoreStatus, service string, report isolation.Report, at metav1.Time) {
	if status.Isolation == nil {
		status.Isolation = &RestoreIsolation{}
	}
	rec := status.Isolation
	rec.Checks = slices.DeleteFunc(rec.Checks, func(c IsolationCheck) bool { return c.Service == service })
	for _, c := range report.Checks {
		rec.Checks = append(rec.Checks, IsolationCheck{Service: service, Name: c.Name, Address: c.Address, Result: c.Result})
	}
	if rec.CheckedAt == nil || rec.CheckedAt.Before(&at) {
		rec.CheckedAt = &at
	}
}

// isolated records that every service's check passed.
func isolated(status *restoreStatus) {
	if status.Isolation == nil {
		status.Isolation = &RestoreIsolation{}
	}
	report := isolation.Report{Isolated: true}
	for _, c := range status.Isolation.Checks {
		report.Checks = append(report.Checks, isolation.Check{Name: c.Name, Address: c.Address, Result: c.Result})
	}
	status.Isolation.Result, status.Isolation.Message = IsolationPassed, report.Summary()
}
