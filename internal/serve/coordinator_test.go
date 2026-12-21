package serve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// A pass that reached every run reports itself complete, and coordinate records its time; a pass whose listing failed
// is incomplete, so the time a rollout's health check reads stops advancing.
func TestTheCoordinatorRecordsOnlyCompletePasses(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
	listed := map[schema.GroupVersionResource]string{
		coordinator.Tiers: "BackupTierList", coordinator.BoundSets: "DataSetList",
		coordinator.Backups: "BackupList", coordinator.Restores: "RestoreList", api.Imports: "ClusterBackupImportList",
	}
	for name, tc := range map[string]struct {
		fail     string
		complete bool
	}{
		"every run reached":   {complete: true},
		"runs not listed":     {fail: "backups"},
		"restores not listed": {fail: "restores"},
		"imports not listed":  {fail: "clusterbackupimports"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), listed)
			if tc.fail != "" {
				platform.PrependReactor("list", tc.fail, func(k8stesting.Action) (bool, kruntime.Object, error) {
					return true, nil, errors.New("the API server is unavailable")
				})
			}
			scheduler := &coordinator.Scheduler{Platform: platform, Now: func() time.Time { return now }, Log: log}
			runner := &coordinator.Runner{Platform: platform, Kube: fake.NewClientset(), Journal: "backup", Now: func() time.Time { return now }, Log: log}
			if got := coordinatorPass(t.Context(), scheduler, runner, log); got != tc.complete {
				t.Fatalf("complete = %v, want %v", got, tc.complete)
			}
			passed := (&metrics.Registry{}).New("yoink_coordinator_pass_timestamp_seconds", "gauge", "")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			coordinate(ctx, scheduler, runner, extraPass{"none", func(context.Context) error { return nil }}, nil, time.Hour, passed, log, nil)
			v, ok := passed.Value(nil)
			if ok != tc.complete || (ok && v != float64(now.Unix())) {
				t.Fatalf("pass time = %v (set %v), want set %v at %d", v, ok, tc.complete, now.Unix())
			}
		})
	}
}

// A wake runs the next pass at once, not after the interval: a run whose Job or Pod changed moves on without waiting
// for the next tick.
func TestAWakeRunsAPassAtOnce(t *testing.T) {
	passes := make(chan struct{}, 8)
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go coordinateEvery(ctx, func() { passes <- struct{}{} }, time.Hour, wake)
	select {
	case <-passes:
	case <-time.After(5 * time.Second):
		t.Fatal("no first pass")
	}
	wake <- struct{}{}
	select {
	case <-passes:
	case <-time.After(5 * time.Second):
		t.Fatal("a wake ran no pass before the interval")
	}
}

// The holds are read on their own schedule while a pass runs: a pass that takes minutes never makes the coordinator
// miss a restore's hold of 30 seconds.
func TestHoldsAreReadWhileAPassRuns(t *testing.T) {
	reads := make(chan struct{}, 8)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go lead(ctx, func(ctx context.Context) error {
		select {
		case reads <- struct{}{}:
		default:
		}
		return nil
	}, 10*time.Millisecond, slog.New(slog.DiscardHandler), func(ctx context.Context) { <-ctx.Done() })
	for i := range 3 {
		select {
		case <-reads:
		case <-time.After(5 * time.Second):
			t.Fatalf("read %d of the holds did not come while the pass ran", i+1)
		}
	}
}

// The watch wakes the coordinator when a run's Job or Pod changes, and when a Backup or a Restore does.
func TestTheWatchWakesTheCoordinatorOnARunsChange(t *testing.T) {
	kube := selectingWatches(fake.NewClientset())
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		coordinator.Backups: "BackupList", coordinator.Restores: "RestoreList",
	})
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := watchRuns(ctx, kube, platform, wake); err != nil {
		t.Fatal(err)
	}
	drain := func() {
		select {
		case <-wake:
		default:
		}
	}
	expectWake := func(what string) {
		t.Helper()
		select {
		case <-wake:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s woke nothing", what)
		}
	}
	drain()
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "step", Labels: map[string]string{api.Key("run"): "uid"}}}
	if _, err := kube.BatchV1().Jobs("shop").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectWake("a run's Job")
	pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "step-x", Labels: map[string]string{api.Key("run"): "uid"}}}
	if _, err := kube.CoreV1().Pods("shop").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectWake("a run's Pod")
	backup := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/v1alpha2", "kind": "Backup", "metadata": map[string]any{"namespace": "shop", "name": "b"}}}
	if _, err := platform.Resource(coordinator.Backups).Namespace("shop").Create(ctx, backup, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectWake("a Backup")
}

// A list Job of an ExternalPointPolicy that ends wakes the coordinator too: the listing it leaves is the evidence a
// copy's exposure is judged by, and the next poll that is due starts at once.
func TestTheWatchWakesTheCoordinatorWhenAListJobEnds(t *testing.T) {
	kube := selectingWatches(fake.NewClientset())
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		coordinator.Backups: "BackupList", coordinator.Restores: "RestoreList",
	})
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "points", Name: "yoink-list-1", Labels: map[string]string{coordinator.LabelExternalPolicy: "snapshots"}}}
	if _, err := kube.BatchV1().Jobs("points").Create(t.Context(), job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := watchRuns(ctx, kube, platform, wake); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := kube.BatchV1().Jobs("points").UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("a list Job that ended woke nothing")
	}
}

// An access Job, the coordinator's own reading of one copy, that ends wakes the coordinator: the reading is the
// evidence a copy's exposure is judged by.
func TestTheWatchWakesTheCoordinatorWhenAnAccessJobEnds(t *testing.T) {
	kube := selectingWatches(fake.NewClientset())
	platform := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		coordinator.Backups: "BackupList", coordinator.Restores: "RestoreList",
	})
	job := &batch.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "points", Name: "yoink-access-1", Labels: map[string]string{coordinator.LabelExternalAccess: "snapshots"}}}
	if _, err := kube.BatchV1().Jobs("points").Create(t.Context(), job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	wake := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := watchRuns(ctx, kube, platform, wake); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
	}
	job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := kube.BatchV1().Jobs("points").UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("an access Job that ended woke nothing")
	}
}

// selectingWatches makes the fake clientset's watches deliver only the objects their label selector selects, as an
// API server's do; the fake's own deliver every object. A watch starts at the resource version its informer listed,
// so a change between the list and the watch is delivered, as an API server delivers it.
func selectingWatches(kube *fake.Clientset) *fake.Clientset {
	kube.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		selector, version := labels.Everything(), ""
		if a, ok := action.(k8stesting.WatchActionImpl); ok {
			if a.WatchRestrictions.Labels != nil {
				selector = a.WatchRestrictions.Labels
			}
			version = a.WatchRestrictions.ResourceVersion
		}
		w, err := kube.Tracker().Watch(action.GetResource(), action.GetNamespace(), metav1.ListOptions{ResourceVersion: version})
		if err != nil {
			return true, nil, err
		}
		return true, watch.Filter(w, func(e watch.Event) (watch.Event, bool) {
			o, ok := e.Object.(metav1.Object)
			return e, ok && selector.Matches(labels.Set(o.GetLabels()))
		}), nil
	})
	return kube
}

// A move that lost an optimistic-lock race, the run changed by another write since the pass read it, is an expected
// race the next pass carries on from: logged at debug. Every other failed move stays an error.
func TestAMoveThatLostARaceIsNoError(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	conflict := apierrors.NewConflict(schema.GroupResource{Group: api.Group, Resource: "restores"}, "r", errors.New("the object has been modified"))
	moveFailed(log, "restore", fmt.Errorf("write the status: %w", conflict), "restore", "r")
	if strings.Contains(out.String(), "level=ERROR") || !strings.Contains(out.String(), "level=DEBUG") {
		t.Fatalf("a conflict: %s", out.String())
	}
	out.Reset()
	moveFailed(log, "restore", errors.New("list the Jobs: forbidden"), "restore", "r")
	if !strings.Contains(out.String(), "level=ERROR") || !strings.Contains(out.String(), "restore move failed") {
		t.Fatalf("another failure: %s", out.String())
	}
}

func TestCandidateFlags(t *testing.T) {
	base := []string{"--cluster", "c", "--journal", "j", "--image", "registry.example/i@sha256:" + strings.Repeat("a", 64)}
	file := "--change-test-platform-digest-file=/candidate/digest"
	ns := "--change-test-candidate-namespace=fixtures"
	for _, args := range [][]string{{file}, {ns}, {file, "--change-test-candidate-namespace=*"}, {file, ns, "--change-test-platform-image=sha256:" + strings.Repeat("b", 64)}} {
		if err := runCoordinator(t.Context(), append(base, args...), nil); err == nil || !strings.Contains(err.Error(), "--change-test-platform-digest-file") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	// Parsing the flags must not open the mounted file on a deployment checker.
	if err := runCoordinator(t.Context(), append(base, file, ns), nil); err == nil || !strings.Contains(err.Error(), "--isolation-probe") {
		t.Fatalf("expected probe validation, got %v", err)
	}
}
