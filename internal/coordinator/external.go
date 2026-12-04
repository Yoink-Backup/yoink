package coordinator

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

// maxListError is the longest listing error a DataSet's status holds.
const maxListError = 1024

// externalStatus is a DataSet's status.external as the coordinator writes it (v1alpha2.DataSetExternal).
type externalStatus struct {
	LastListed       string            `json:"lastListed,omitempty"`
	ListError        string            `json:"listError,omitempty"`
	Newest           string            `json:"newest,omitempty"`
	NewestPoint      string            `json:"newestPoint,omitempty"`
	Oldest           string            `json:"oldest,omitempty"`
	Points           int64             `json:"points,omitempty"`
	RemovedEarly     int64             `json:"removedEarly,omitempty"`
	LastRemovedEarly string            `json:"lastRemovedEarly,omitempty"`
	Resource         *externalResource `json:"resource,omitempty"`
	Schedule         *externalSchedule `json:"schedule,omitempty"`
	StoredBytes      int64             `json:"storedBytes,omitempty"`
}

type externalResource struct {
	ID       string `json:"id,omitempty"`
	Location string `json:"location,omitempty"`
}

type externalSchedule struct {
	Disabled  bool   `json:"disabled,omitempty"`
	Every     string `json:"every,omitempty"`
	Retention string `json:"retention,omitempty"`
}

// observedStatus is the status.external of a data set the age reader observes itself, from the reader's finding: the
// reader has no write access, so the coordinator records what it found.
func observedStatus(f api.ExternalFinding) externalStatus {
	now := externalStatus{LastListed: stamp(f.Listed), Newest: stamp(f.Newest), ListError: f.Error}
	if len(now.ListError) > maxListError {
		now.ListError = now.ListError[:maxListError]
	}
	if f.Location != "" {
		now.Resource = &externalResource{Location: f.Location}
	}
	return now
}

// recordExternal stores a DataSet's status.external when it changed. A later listing that found the same is no change
// until the recorded listing time lags by more than measuredLag.
func recordExternal(ctx context.Context, platform dynamic.Interface, ds *unstructured.Unstructured, now externalStatus) error {
	var before externalStatus
	if raw, found, _ := unstructured.NestedMap(ds.Object, "status", "external"); found {
		_ = api.Decode(map[string]any{"external": raw}, &before, "external")
	}
	lagging := before
	lagging.LastListed = now.LastListed
	if sameMeasured(before.LastListed, now.LastListed) && reflect.DeepEqual(lagging, now) {
		return nil
	}
	// a merge patch keeps what it does not name: every field that left is named as null
	raw, err := json.Marshal(now)
	if err != nil {
		return err
	}
	fields := map[string]any{"lastListed": nil, "listError": nil, "newest": nil, "newestPoint": nil, "oldest": nil, "points": nil, "removedEarly": nil, "lastRemovedEarly": nil,
		"resource": nil, "schedule": nil, "storedBytes": nil}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": ds.GetResourceVersion()}, "status": map[string]any{"external": fields}})
	if err != nil {
		return err
	}
	saved, err := platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Patch(ctx, ds.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: "yoink-external"}, "status")
	if err != nil {
		return fmt.Errorf("the external points of DataSet %s/%s: %w", ds.GetNamespace(), ds.GetName(), err)
	}
	ds.Object = saved.Object
	return nil
}

// setDataSetCondition stores one condition of a DataSet's status when its status, reason or message changed; the
// transition time stays while the status does. ds becomes the DataSet as stored.
func setDataSetCondition(ctx context.Context, platform dynamic.Interface, ds *unstructured.Unstructured, want map[string]any, now time.Time) error {
	kind := want["type"]
	conditions, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions")
	at := -1
	for i, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == kind {
			at = i
			if m["status"] == want["status"] && m["reason"] == want["reason"] && m["message"] == want["message"] {
				return nil
			}
			if m["status"] == want["status"] {
				want["lastTransitionTime"] = m["lastTransitionTime"]
			}
		}
	}
	if want["lastTransitionTime"] == nil {
		want["lastTransitionTime"] = now.UTC().Format(time.RFC3339)
	}
	if at < 0 {
		conditions = append(conditions, want)
	} else {
		conditions[at] = want
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": ds.GetResourceVersion()},
		"status": map[string]any{"conditions": conditions}})
	if err != nil {
		return err
	}
	saved, err := platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Patch(ctx, ds.GetName(), types.MergePatchType, patch, metav1.PatchOptions{}, "status")
	if err != nil {
		return err
	}
	// the next condition of the same pass is set on what this one left
	ds.Object = saved.Object
	return nil
}
