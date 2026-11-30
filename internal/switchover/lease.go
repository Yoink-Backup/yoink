package switchover

import (
	"context"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// LeaseName is the Lease that holds a cluster for one switchover run.
const LeaseName = "yoink-switchover"

// KubernetesLease holds a cluster for a run with a coordination.k8s.io Lease in Namespace, signed in with the
// person's binding (the keys server, token and ca.crt): a second run finds it and is told who holds it.
type KubernetesLease struct {
	Namespace string
	Now       func() time.Time
}

func client(binding string) (kubernetes.Interface, error) {
	keys, err := readKeys(binding)
	if err != nil {
		return nil, err
	}
	cfg := &rest.Config{
		Host:            strings.TrimSpace(string(keys["server"])),
		BearerToken:     strings.TrimSpace(string(keys["token"])),
		TLSClientConfig: rest.TLSClientConfig{CAData: keys["ca.crt"]},
		Timeout:         30 * time.Second,
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("the binding %s names no server", binding)
	}
	return kubernetes.NewForConfig(cfg)
}

// Take creates the Lease, or takes it again when this run holds it already.
func (l KubernetesLease) Take(ctx context.Context, binding, runID, holder string) error {
	c, err := client(binding)
	if err != nil {
		return err
	}
	identity := runID + " " + holder
	now := metav1.NewMicroTime(l.Now())
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: LeaseName, Namespace: l.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "yoink"}},
		Spec:       coordinationv1.LeaseSpec{HolderIdentity: &identity, AcquireTime: &now, RenewTime: &now},
	}
	_, err = c.CoordinationV1().Leases(l.Namespace).Create(ctx, lease, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	live, err := c.CoordinationV1().Leases(l.Namespace).Get(ctx, LeaseName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	if live.Spec.HolderIdentity == nil || !strings.HasPrefix(*live.Spec.HolderIdentity, runID+" ") {
		held := "someone"
		if live.Spec.HolderIdentity != nil {
			held = *live.Spec.HolderIdentity
		}
		return fmt.Errorf("another switchover holds this cluster: %s (the Lease %s/%s)", held, l.Namespace, LeaseName)
	}
	return nil
}

// Release deletes the Lease if this run holds it.
func (l KubernetesLease) Release(ctx context.Context, binding, runID string) error {
	c, err := client(binding)
	if err != nil {
		return err
	}
	live, err := c.CoordinationV1().Leases(l.Namespace).Get(ctx, LeaseName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if live.Spec.HolderIdentity == nil || !strings.HasPrefix(*live.Spec.HolderIdentity, runID+" ") {
		return nil
	}
	return c.CoordinationV1().Leases(l.Namespace).Delete(ctx, LeaseName, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &live.UID}})
}

// RESTConfig is a client configuration for a binding's keys: server, token and ca.crt.
func RESTConfig(keys map[string]string) (*rest.Config, error) {
	cfg := &rest.Config{
		Host:            strings.TrimSpace(keys["server"]),
		BearerToken:     strings.TrimSpace(keys["token"]),
		TLSClientConfig: rest.TLSClientConfig{CAData: []byte(keys["ca.crt"])},
		Timeout:         30 * time.Second,
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("the binding names no server")
	}
	return cfg, nil
}
