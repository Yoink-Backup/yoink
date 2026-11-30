package statusview

import (
	"cmp"
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// ReadSwitchovers lists the cluster's Switchover records, the runs a switchover wrote into it, newest first. The client
// is the person's own: the API server decides whether they may list them.
func ReadSwitchovers(ctx context.Context, client dynamic.Interface) ([]v1alpha2.Switchover, error) {
	found, _, err := list(ctx, client.Resource(api.Switchovers), func(o *unstructured.Unstructured) (v1alpha2.Switchover, bool, error) {
		var s v1alpha2.Switchover
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &s)
		return s, err == nil, err
	})
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(found, func(a, b v1alpha2.Switchover) int {
		return cmp.Or(SwitchoverStarted(b).Compare(SwitchoverStarted(a).Time), cmp.Compare(b.Name, a.Name))
	})
	return found, nil
}

// ReadSwitchover reads one Switchover record by its name, the run's ID.
func ReadSwitchover(ctx context.Context, client dynamic.Interface, name string) (v1alpha2.Switchover, error) {
	var s v1alpha2.Switchover
	o, err := client.Resource(api.Switchovers).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return s, err
	}
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &s)
	return s, err
}

// SwitchoverStarted is when the run started, or when its record was written where it records no start.
func SwitchoverStarted(s v1alpha2.Switchover) metav1.Time {
	if s.Spec.Started != nil {
		return *s.Spec.Started
	}
	return s.CreationTimestamp
}
