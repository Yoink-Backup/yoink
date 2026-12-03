package offline

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// A procedure step whose replay restored nothing succeeds with the reason RestoredNothing, which its record keeps, and
// fails instead when the plan's step requires restored objects (requireRestored); a full restore records no reason.
func TestAProcedureStepThatRestoredNothingSaysSoOrFails(t *testing.T) {
	nothing := &replay.Report{Outcome: replay.RestoredNothing, Message: "2 steps succeeded; restored nothing: restore-1 reported 0 objects", Directory: "/run/r"}
	rec := &switchover.StepRecord{}
	if err := procedureOutcome(nothing, v1alpha2.SwitchoverPlanStep{Action: "restore"}, rec); err != nil {
		t.Fatal(err)
	}
	if rec.Reason != api.RestoredNothing || !strings.Contains(rec.Message, "restored nothing: restore-1 reported 0 objects") || rec.Outputs["outcome"] != api.RestoredNothing {
		t.Fatalf("the record: %+v", rec)
	}
	rec = &switchover.StepRecord{}
	err := procedureOutcome(nothing, v1alpha2.SwitchoverPlanStep{Action: "restore", RequireRestored: true}, rec)
	if err == nil || !strings.Contains(err.Error(), "restored nothing") || !strings.Contains(err.Error(), "requireRestored") {
		t.Fatalf("a step that requires restored objects fails: %v", err)
	}
	rec = &switchover.StepRecord{}
	if err := procedureOutcome(&replay.Report{Outcome: replay.Succeeded, Directory: "/run/r"}, v1alpha2.SwitchoverPlanStep{Action: "restore"}, rec); err != nil || rec.Reason != "" {
		t.Fatalf("a full restore: %v %+v", err, rec)
	}
	if err := procedureOutcome(&replay.Report{Outcome: replay.Failed, Message: "restore-1 failed", Directory: "/run/r"}, v1alpha2.SwitchoverPlanStep{Action: "restore"}, &switchover.StepRecord{}); err == nil {
		t.Fatal("a failed replay fails the step")
	}
}

// switchover status names a step that restored nothing, with its message.
func TestTheStatusNamesAStepThatRestoredNothing(t *testing.T) {
	dir := t.TempDir()
	j := switchover.Journal{Version: 1, ID: "sw-1", Mode: "fresh", Outcome: switchover.Succeeded, Phases: []switchover.PhaseRecord{{Name: "restore", State: switchover.Succeeded, Steps: []switchover.StepRecord{
		{Name: "objects", Type: "procedure", State: switchover.Succeeded, Reason: api.RestoredNothing, Message: "restored nothing: restore-1 reported 0 objects"},
		{Name: "data", Type: "data", State: switchover.Succeeded},
	}}}}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, switchover.JournalFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	e := &Env{Out: &out, Err: &out}
	if err := e.switchoverStatus([]string{"--in", dir}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "objects                      Succeeded, restored nothing: restore-1 reported 0 objects") {
		t.Fatalf("status:\n%s", out.String())
	}
	if strings.Contains(out.String(), "data                         Succeeded,") {
		t.Fatalf("a full step names no reason:\n%s", out.String())
	}
}
