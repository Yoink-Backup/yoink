package switchover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

var leaseNow = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

// fakeLeases is a KubernetesLease on a fake cluster whose clock the test sets.
func fakeLeases(t *testing.T, objects ...*coordinationv1.Lease) (*KubernetesLease, *kubefake.Clientset, *time.Time) {
	t.Helper()
	c := kubefake.NewClientset()
	for _, o := range objects {
		if _, err := c.CoordinationV1().Leases(o.Namespace).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	now := leaseNow
	return &KubernetesLease{
		Namespace: "kube-system", Duration: 15 * time.Minute, Now: func() time.Time { return now },
		Client: func(string) (kubernetes.Interface, error) { return c, nil },
	}, c, &now
}

func heldLease(holder string, renewed time.Time, seconds *int32) *coordinationv1.Lease {
	at := metav1.NewMicroTime(renewed)
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: "kube-system", UID: "u-1"},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &holder, AcquireTime: &at, RenewTime: &at, LeaseDurationSeconds: seconds},
	}
}

func liveLease(t *testing.T, c kubernetes.Interface) *coordinationv1.Lease {
	t.Helper()
	l, err := c.CoordinationV1().Leases("kube-system").Get(context.Background(), LeaseName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func seconds(n int32) *int32 { return &n }

// A run's Lease expires: it carries its duration, and every renewal moves its renewTime on.
func TestARunsLeaseCarriesItsDurationAndIsRenewed(t *testing.T) {
	l, c, now := fakeLeases(t)
	took, err := l.Take(context.Background(), "", "sw-1", "a person")
	if err != nil || took != "" {
		t.Fatalf("take: %q %v", took, err)
	}
	lease := liveLease(t, c)
	if d := lease.Spec.LeaseDurationSeconds; d == nil || *d != 900 {
		t.Fatalf("leaseDurationSeconds %v", d)
	}
	*now = now.Add(time.Minute)
	if err := l.Renew(context.Background(), "", "sw-1"); err != nil {
		t.Fatal(err)
	}
	if got := liveLease(t, c).Spec.RenewTime.Time; !got.Equal(*now) {
		t.Fatalf("renewTime %s, want %s", got, *now)
	}
}

// A Lease another run renewed within its duration belongs to a live run, wherever it runs: it is never taken over.
// One whose renewTime is older than its duration is a dead run's: the next run takes it over and says whose it was.
func TestOnlyALeaseItsHolderStoppedRenewingIsTakenOver(t *testing.T) {
	for _, tc := range []struct {
		name    string
		renewed time.Duration
		seconds *int32
		refused bool
	}{
		{"renewed within its duration", -14 * time.Minute, seconds(900), true},
		{"not renewed for its duration", -16 * time.Minute, seconds(900), false},
		{"without a duration, from an earlier release", -24 * time.Hour, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, c, _ := fakeLeases(t, heldLease("sw-0 another person", leaseNow.Add(tc.renewed), tc.seconds))
			took, err := l.Take(context.Background(), "", "sw-1", "a person")
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "another switchover holds this cluster: sw-0 another person") {
					t.Fatalf("took a live run's Lease: %q %v", took, err)
				}
				if tc.seconds == nil && !strings.Contains(err.Error(), "release-lease") {
					t.Fatalf("no way out named: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(took, "sw-0 another person") || !strings.Contains(took, "08:44:00") {
				t.Fatalf("the takeover names %q", took)
			}
			lease := liveLease(t, c)
			if *lease.Spec.HolderIdentity != "sw-1 a person" || !lease.Spec.RenewTime.Time.Equal(leaseNow) || lease.Spec.LeaseTransitions == nil || *lease.Spec.LeaseTransitions != 1 {
				t.Fatalf("the Lease after the takeover: %+v", lease.Spec)
			}
		})
	}
}

// A renewal finds out when the Lease is no longer the run's, given back by a person or taken over by another run
// after the run could not renew it for its duration: the run has lost it.
func TestARenewalTellsWhenTheLeaseIsLost(t *testing.T) {
	l, c, _ := fakeLeases(t, heldLease("sw-2 another person", leaseNow, seconds(900)))
	err := l.Renew(context.Background(), "", "sw-1")
	if !errors.Is(err, ErrLeaseLost) || !strings.Contains(err.Error(), "sw-2 another person") {
		t.Fatalf("renewing another run's Lease: %v", err)
	}
	if err := c.CoordinationV1().Leases("kube-system").Delete(context.Background(), LeaseName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := l.Renew(context.Background(), "", "sw-1"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("renewing a Lease that is gone: %v", err)
	}
	if _, err := c.CoordinationV1().Leases("kube-system").Get(context.Background(), LeaseName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the renewal made a Lease: %v", err)
	}
}

// Held says who holds a cluster's Lease, when it was renewed last and whether its holder is still alive.
func TestHeldNamesTheHolderAndWhetherItLives(t *testing.T) {
	l, _, now := fakeLeases(t, heldLease("sw-0 another person", leaseNow, seconds(900)))
	h, err := l.Held(context.Background(), "")
	if err != nil || h == nil || h.Run != "sw-0" || h.Identity != "sw-0 another person" || !h.Live {
		t.Fatalf("held %+v %v", h, err)
	}
	*now = now.Add(16 * time.Minute)
	if h, err = l.Held(context.Background(), ""); err != nil || h.Live {
		t.Fatalf("held %+v %v", h, err)
	}
}
