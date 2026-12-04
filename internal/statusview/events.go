package statusview

import (
	"cmp"
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// Event is one Kubernetes Event on a run or a data set, as it was written: the platform's word on what happened.
type Event struct {
	// UID identifies the row across live console updates.
	UID                           string `json:"-"`
	Type, Reason, Message, Source string
	// Namespace and Object name the object it is on, Count how often it happened, Last when it happened last.
	Namespace, Object string
	Count             int32
	Last              metav1.Time
}

// Tone is the Event's pill: a warning, or a normal note.
func (e Event) Tone() string {
	if e.Type == corev1.EventTypeWarning {
		return "warn"
	}
	return "off"
}

var events = schema.GroupVersionResource{Version: "v1", Resource: "events"}

// ReadEvents lists the caller-visible Events of a namespace that a field selector (involvedObject.kind=…) matches,
// newest first.
func ReadEvents(ctx context.Context, client dynamic.Interface, namespace, selector string) ([]Event, error) {
	list, err := client.Resource(events).Namespace(namespace).List(ctx, metav1.ListOptions{FieldSelector: selector})
	if err != nil {
		return nil, err
	}
	found := make([]Event, 0, len(list.Items))
	for _, item := range list.Items {
		var e corev1.Event
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &e); err != nil {
			return nil, err
		}
		count, last := e.Count, e.LastTimestamp
		if e.Series != nil {
			count = cmp.Or(e.Series.Count, count)
			if !e.Series.LastObservedTime.IsZero() {
				last = metav1.NewTime(e.Series.LastObservedTime.Time)
			}
		}
		if last.IsZero() {
			last = metav1.NewTime(e.EventTime.Time)
		}
		if last.IsZero() {
			last = e.CreationTimestamp
		}
		found = append(found, Event{UID: string(e.UID), Type: e.Type, Reason: e.Reason, Message: e.Message, Source: cmp.Or(e.Source.Component, e.ReportingController),
			Namespace: e.Namespace, Object: e.InvolvedObject.Name, Count: max(count, 1), Last: last})
	}
	slices.SortStableFunc(found, func(a, b Event) int { return b.Last.Compare(a.Last.Time) })
	return found, nil
}
