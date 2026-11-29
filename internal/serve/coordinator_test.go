package serve

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
		coordinator.Backups: "BackupList", coordinator.Restores: "RestoreList",
	}
	for name, tc := range map[string]struct {
		fail     string
		complete bool
	}{
		"every run reached":   {complete: true},
		"runs not listed":     {fail: "backups"},
		"restores not listed": {fail: "restores"},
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
			coordinate(ctx, scheduler, runner, time.Hour, passed, log)
			v, ok := passed.Value(nil)
			if ok != tc.complete || (ok && v != float64(now.Unix())) {
				t.Fatalf("pass time = %v (set %v), want set %v at %d", v, ok, tc.complete, now.Unix())
			}
		})
	}
}
