package coordinator

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// getCreator is a typed client of one kind in one namespace, as client-go's are.
type getCreator[T any] interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions) (T, error)
	Create(ctx context.Context, obj T, opts metav1.CreateOptions) (T, error)
}

// getOrCreate returns the object of want's name, and creates it only when none exists. It reads first: an API server
// whose ResourceQuota for the namespace is used up refuses the create of an object that already exists as Forbidden
// (quota admission runs before the name's conflict), so creating on every pass would fail a run whose objects all
// exist, as a restore test's target Pod in a full namespace did. existed says that the object was already there, for
// the callers that check it is theirs.
func getOrCreate[T metav1.Object](ctx context.Context, c getCreator[T], want T) (got T, existed bool, err error) {
	got, err = c.Get(ctx, want.GetName(), metav1.GetOptions{})
	if err == nil {
		return got, true, nil
	}
	if !apierrors.IsNotFound(err) {
		return got, false, err
	}
	got, err = c.Create(ctx, want, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		got, err = c.Get(ctx, want.GetName(), metav1.GetOptions{})
		return got, true, err
	}
	return got, false, err
}
