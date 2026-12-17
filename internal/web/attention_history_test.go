package web

import (
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestAttentionRequiresEvidenceOfAnUnlistedPoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Status)
		want   int
	}{
		{"only the old point has left the inventory", func(*Status) {}, 0},
		{"still retained", func(s *Status) { s.Backups[0].Point.ID = "old" }, 1},
		{"no inventory cursor", func(s *Status) { s.BackupVersion = "" }, 1},
		{"unreadable", func(s *Status) { s.BackupsUnreadable = true }, 1},
		{"recreated", func(s *Status) { s.DataSets[0].UID = "other" }, 1},
		{"no current backup", func(s *Status) { s.Backups = nil }, 1},
		{"unknown point", func(s *Status) { s.Restores[0].RequestedPoint = "" }, 1},
		{"ordinary failure", func(s *Status) { s.Restores[0].ReplacementCheck = false }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Status{Cluster: "east", BackupVersion: "7", DataSets: []statusview.DataSet{{Namespace: "shop", Name: "orders", UID: "one"}},
				Backups:  []statusview.Run{{Namespace: "shop", DataSet: "orders", Phase: api.RunSucceeded, Point: &statusview.Point{ID: "fresh"}, Finished: measured(time.Minute)}},
				Restores: []statusview.Restore{{Namespace: "shop", DataSet: "orders", Name: "check", SourceUID: "one", RequestedPoint: "old", Mode: api.ModeDrill, Phase: api.Failed, ReplacementCheck: true}}}
			tc.change(&s)
			d := dashboard{Status: s}
			v := fleetView{Results: []fleetResult{{Cluster: "east", Status: &s}}}
			if len(d.Attention().Restores) != tc.want || len(v.Attention().Restores) != tc.want || len(v.restores()) != 1 || s.Restores[0].Phase != api.Failed {
				t.Fatal("unexpected overview or changed run history")
			}
		})
	}
}

func TestRetiredExternalResource(t *testing.T) {
	o := &unstructured.Unstructured{Object: map[string]any{
		"spec":   map[string]any{"points": "External", "procedureRef": map[string]any{"name": "snapshots"}},
		"status": map[string]any{"external": map[string]any{"resource": map[string]any{"id": "db-a"}, "lastListed": "2026-01-01T00:00:00Z"}},
	}}
	o.SetLabels(map[string]string{api.Key("external-point-policy"): "daily"})
	for _, tc := range []struct {
		name, marker string
		change       func(*statusview.ExternalPoints)
		want         string
	}{
		{"no decision", "", nil, "No point"}, {"retired", "db-a", nil, "Retired"}, {"different resource", "db-b", nil, "No point"},
		{"reappeared", "db-a", func(x *statusview.ExternalPoints) { x.Newest = measured(time.Minute); x.Points = 1 }, "Observed"},
		{"listing failed", "db-a", func(x *statusview.ExternalPoints) { x.ListError = "timeout" }, "Listing failed"},
		{"schedule", "db-a", func(x *statusview.ExternalPoints) { x.Every = "1h" }, "No point"},
		{"open copy", "db-a", func(x *statusview.ExternalPoints) { x.OpenCopies = []statusview.ExternalCopy{{ID: "copy"}} }, "No point"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o.SetAnnotations(map[string]string{api.Key("external-resource"): "db-a", api.Key("retired-resource"): tc.marker})
			d, ok, err := statusview.DataSetView(o)
			if err != nil || !ok {
				t.Fatalf("projection: %v", err)
			}
			if tc.change != nil {
				tc.change(d.ExternalPoints)
			}
			if state := externalState(d, time.Now()); state.Label != tc.want || tc.want == "Retired" && (state.Tone != "off" || assessHealth(d, procedureEvidence{}, time.Now()).Rank() < 2) {
				t.Fatalf("state %+v", state)
			}
		})
	}
}
