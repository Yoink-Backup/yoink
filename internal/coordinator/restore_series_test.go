package coordinator

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/reader"
)

// A restore test that passes shows in the age reader's restore series at once: the coordinator writes its record
// before the Restore reports its end, and the reader serves yoink_restore_passed, yoink_restore_timestamp_seconds,
// yoink_restore_seconds and yoink_restore_data_age_seconds from it. They had no writer left once the copier's restore
// tests were removed: the reader went on serving the last repository record, which read as passed for good.
func TestAPassedRestoreTestShowsInTheReadersRestoreSeries(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	// a person's test counts for the point the newest Backup sealed
	sealedBackup(t, e, "orders-run", point, e.now.Add(-time.Hour))
	restore.SetCreationTimestamp(metav1.NewTime(e.now.Add(-time.Minute).Truncate(time.Second)))
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r := &reader.Reader{Now: func() time.Time { return e.now }, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	reg := &metrics.Registry{}
	r.Register(reg)
	poll := func() string {
		t.Helper()
		observed, err := reader.Sources(t.Context(), e.platform)
		if err != nil {
			t.Fatal(err)
		}
		r.Restored = observed.Restored
		r.Poll(t.Context())
		var out bytes.Buffer
		reg.Write(&out)
		return out.String()
	}
	if out := poll(); strings.Contains(out, "yoink_restore_passed{") {
		t.Fatalf("a restore series before any restore ended:\n%s", out)
	}
	drillRun{t, e, restore, cat}.pass()
	out := poll()
	made, _ := time.Parse(time.RFC3339, "2026-11-27T12:00:00Z")
	labels := `{dataset="shop/orders",tier="t1",type="drill"} `
	for _, want := range []string{
		"yoink_restore_passed" + labels + "1\n",
		"yoink_restore_timestamp_seconds" + labels + fmt.Sprint(e.now.Unix()) + "\n",
		"yoink_restore_seconds" + labels + "60\n",
		"yoink_restore_data_age_seconds" + labels + fmt.Sprint(int64(e.now.Add(-time.Minute).Truncate(time.Second).Sub(made).Seconds())) + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

// A replacement check's record and its DataSet's summary say it is one, so the reader keeps it apart from the restore
// tests, and the status keeps the newest restore test however many replacement checks follow it.
func TestAReplacementChecksRecordSaysItIsOne(t *testing.T) {
	restore := object(g, "Restore", "shop", "orders-replace-0a1b2c3d4e", map[string]any{"mode": "drill", "dataSetRef": map[string]any{"name": "orders"},
		"replacementCheck": map[string]any{"kind": "ClusterBackupRuntime", "name": "postgres-17"}})
	now := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	rec := recordOf(restore, restoreSpec{Mode: "drill"}, restoreStatus{Phase: "Succeeded"}, "t1", now)
	if rec.Check != "replacement" || summaryOf(rec).Check != "replacement" {
		t.Fatalf("record %+v", rec)
	}
	test := RestoreRecord{Restore: "orders-test", Mode: "drill", Phase: "Failed", Finished: stamp(now.Add(-time.Hour))}
	records := []RestoreRecord{test}
	for i := range shownRestores + 2 {
		r := rec
		r.Restore = fmt.Sprintf("orders-replace-%d", i)
		records = append(records, r)
	}
	if shown := shownRecords(records); shown[0].Restore != "orders-test" {
		t.Fatalf("the newest restore test went from the status: %+v", shown[0])
	}
}
