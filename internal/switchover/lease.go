package switchover

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"

	"github.com/Yoink-Backup/yoink/internal/kubeapi"
)

// LeaseName is the Lease that holds a cluster for one switchover run.
const LeaseName = "yoink-switchover"

// DefaultLeaseDuration is how long a run's Lease holds a cluster after its last renewal (--lease-duration), and
// DefaultLeaseRenewEvery how often a run renews it while one of its commands runs (Options.LeaseRenewEvery). The
// duration is far above the interval, so that a live run keeps its Lease through API requests that fail for minutes.
const (
	DefaultLeaseDuration   = 15 * time.Minute
	DefaultLeaseRenewEvery = time.Minute
)

// MinLeaseRenewals is how many renewal intervals a Lease's duration spans at least: a live run whose renewals fail
// that many times in a row still holds its Lease.
const MinLeaseRenewals = 5

// ErrLeaseLost is the error of a renewal that finds the run's Lease gone or held by another run.
var ErrLeaseLost = errors.New("the run no longer holds the cluster's switchover Lease")

// KubernetesLease holds a cluster for a run with a coordination.k8s.io Lease in Namespace, signed in with the
// person's binding (of the format kubernetes-api): a second run finds it and is told who holds it. The Lease carries
// its Duration (DefaultLeaseDuration when zero), and the run renews it while it runs (Renew): a Lease whose renewTime
// is older than its duration is a run's that ended without giving it back, which the next run takes over.
type KubernetesLease struct {
	Namespace string
	Duration  time.Duration
	Now       func() time.Time
	// Client signs in to the cluster of a binding; nil reads the binding's keys (tests replace it).
	Client func(binding string) (kubernetes.Interface, error)
}

func client(binding string) (kubernetes.Interface, error) {
	keys, err := readKeys(binding)
	if err != nil {
		return nil, err
	}
	cfg, err := kubeapi.RESTConfig(stringKeys(keys))
	if err != nil {
		return nil, fmt.Errorf("the binding %s: %w", binding, err)
	}
	return kubernetes.NewForConfig(cfg)
}

func (l KubernetesLease) leases(binding string) (coordinationv1client.LeaseInterface, error) {
	open := l.Client
	if open == nil {
		open = client
	}
	c, err := open(binding)
	if err != nil {
		return nil, err
	}
	return c.CoordinationV1().Leases(l.Namespace), nil
}

func (l KubernetesLease) duration() time.Duration {
	if l.Duration <= 0 {
		return DefaultLeaseDuration
	}
	return l.Duration
}

func (l KubernetesLease) durationSeconds() *int32 {
	s := int32(l.duration() / time.Second)
	return &s
}

// Take creates the Lease, takes it again when this run holds it already, or takes it over from a run that stopped
// renewing it for its duration; took then names that run and when it renewed the Lease last.
func (l KubernetesLease) Take(ctx context.Context, binding, runID, holder string) (took string, err error) {
	c, err := l.leases(binding)
	if err != nil {
		return "", err
	}
	identity := runID + " " + holder
	now := metav1.NewMicroTime(l.Now())
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: l.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "yoink"}},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity: &identity, AcquireTime: &now, RenewTime: &now, LeaseDurationSeconds: l.durationSeconds(),
		},
	}
	_, err = c.Create(ctx, lease, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	live, err := c.Get(ctx, LeaseName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	h := holding(live, l.Now())
	switch {
	case h.Run == runID:
		// this run's, from an earlier command of it: renewed from now on
		return "", l.renew(ctx, c, live)
	case h.Duration == 0:
		return "", fmt.Errorf("another switchover holds this cluster: %s (the Lease %s/%s, which carries no duration, so it never expires: once that run has ended, give it back with switchover release-lease --run %s)",
			h.Identity, l.Namespace, LeaseName, h.Run)
	case h.Live:
		return "", fmt.Errorf("another switchover holds this cluster: %s (the Lease %s/%s, renewed %s, expires after %s without a renewal)",
			h.Identity, l.Namespace, LeaseName, h.renewed(), h.Duration)
	}
	transitions := int32(1)
	if live.Spec.LeaseTransitions != nil {
		transitions = *live.Spec.LeaseTransitions + 1
	}
	taken := live.DeepCopy()
	taken.Spec = coordinationv1.LeaseSpec{
		HolderIdentity: &identity, AcquireTime: &now, RenewTime: &now, LeaseDurationSeconds: l.durationSeconds(), LeaseTransitions: &transitions,
	}
	// the resourceVersion of the expired Lease: a run that renews or takes it at the same moment makes this a conflict
	if _, err := c.Update(ctx, taken, metav1.UpdateOptions{}); err != nil {
		return "", fmt.Errorf("taking over the Lease %s/%s of %s: %w", l.Namespace, LeaseName, h.Identity, err)
	}
	return fmt.Sprintf("took over the Lease %s/%s from %s, which stopped renewing it at %s (its duration %s)",
		l.Namespace, LeaseName, h.Identity, h.renewed(), h.Duration), nil
}

// Renew moves the renewTime of this run's Lease on. It fails with ErrLeaseLost when the Lease is gone or another
// run's, and never makes a Lease.
func (l KubernetesLease) Renew(ctx context.Context, binding, runID string) error {
	c, err := l.leases(binding)
	if err != nil {
		return err
	}
	live, err := c.Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: the Lease %s/%s is gone", ErrLeaseLost, l.Namespace, LeaseName)
	}
	if err != nil {
		return err
	}
	if h := holding(live, l.Now()); h.Run != runID {
		return fmt.Errorf("%w: the Lease %s/%s is held by %s", ErrLeaseLost, l.Namespace, LeaseName, h.Identity)
	}
	return l.renew(ctx, c, live)
}

func (l KubernetesLease) renew(ctx context.Context, c coordinationv1client.LeaseInterface, live *coordinationv1.Lease) error {
	now := metav1.NewMicroTime(l.Now())
	renewed := live.DeepCopy()
	renewed.Spec.RenewTime, renewed.Spec.LeaseDurationSeconds = &now, l.durationSeconds()
	_, err := c.Update(ctx, renewed, metav1.UpdateOptions{})
	return err
}

// Release deletes the Lease if this run holds it.
func (l KubernetesLease) Release(ctx context.Context, binding, runID string) error {
	c, err := l.leases(binding)
	if err != nil {
		return err
	}
	live, err := c.Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if holding(live, l.Now()).Run != runID {
		return nil
	}
	return c.Delete(ctx, LeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &live.UID}})
}

// LeaseHolder is who holds a cluster's switchover Lease: the holder's identity (the run's ID and the person), when it
// renewed the Lease last, its duration (zero: it never expires) and whether a holder renewed it within its duration
// (never for a Lease without one, whose holder nobody can tell alive).
type LeaseHolder struct {
	Identity, Run string
	Renewed       time.Time
	Duration      time.Duration
	Live          bool
}

func (h LeaseHolder) renewed() string {
	if h.Renewed.IsZero() {
		return "never"
	}
	return h.Renewed.UTC().Format(time.RFC3339)
}

// Held says who holds the cluster's Lease; nil when there is none.
func (l KubernetesLease) Held(ctx context.Context, binding string) (*LeaseHolder, error) {
	c, err := l.leases(binding)
	if err != nil {
		return nil, err
	}
	live, err := c.Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	h := holding(live, l.Now())
	return &h, nil
}

// holding reads a Lease's holder at now. A Lease without a duration never expires: it is an earlier release's, which
// never renewed it, so only its run, or a person who knows the run has ended, gives it back.
func holding(lease *coordinationv1.Lease, now time.Time) LeaseHolder {
	h := LeaseHolder{Identity: "someone"}
	if id := lease.Spec.HolderIdentity; id != nil && *id != "" {
		h.Identity = *id
		h.Run, _, _ = strings.Cut(*id, " ")
	}
	switch {
	case lease.Spec.RenewTime != nil:
		h.Renewed = lease.Spec.RenewTime.Time
	case lease.Spec.AcquireTime != nil:
		h.Renewed = lease.Spec.AcquireTime.Time
	}
	if s := lease.Spec.LeaseDurationSeconds; s != nil && *s > 0 {
		h.Duration = time.Duration(*s) * time.Second
	}
	h.Live = h.Duration > 0 && !now.After(h.Renewed.Add(h.Duration))
	return h
}
