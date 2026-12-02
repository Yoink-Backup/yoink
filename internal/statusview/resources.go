package statusview

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
)

func getTyped[T any](ctx context.Context, resource dynamic.ResourceInterface, name string) (T, error) {
	var result T
	obj, err := resource.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return result, err
	}
	err = runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &result)
	return result, err
}

func listTyped[T any](ctx context.Context, resource dynamic.ResourceInterface, selector string) ([]T, error) {
	items, _, err := list(ctx, resource, selector, func(obj *unstructured.Unstructured) (T, bool, error) {
		var item T
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &item)
		return item, true, err
	})
	return items, err
}

// list projects every object the caller may list, leaving out those project says false for.
func list[T any](ctx context.Context, resource dynamic.ResourceInterface, selector string, project func(*unstructured.Unstructured) (T, bool, error)) ([]T, string, error) {
	var version string
	items := []T{}
	opts := metav1.ListOptions{Limit: 200, LabelSelector: selector}
	for {
		page, err := resource.List(ctx, opts)
		if err != nil {
			return nil, "", err
		}
		if opts.Continue == "" {
			version = page.GetResourceVersion()
		}
		for i := range page.Items {
			item, keep, err := project(&page.Items[i])
			if err != nil {
				return nil, "", err
			}
			if keep {
				items = append(items, item)
			}
		}
		opts.Continue = page.GetContinue()
		if opts.Continue == "" {
			return items, version, nil
		}
	}
}
