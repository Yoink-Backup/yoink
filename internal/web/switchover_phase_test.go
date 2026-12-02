package web

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// A phase the run recorded as succeeded whose steps a rollback took back did not leave what it made: it shows that it
// was undone, never that it succeeded.
func TestAPhaseARollbackUndidShowsItWasUndone(t *testing.T) {
	step := func(state string) v1alpha2.SwitchoverStepRecord {
		return v1alpha2.SwitchoverStepRecord{Name: "s-" + state, State: state}
	}
	var s switchoverView
	s.Spec.Outcome = "RolledBack"
	s.Spec.Phases = []v1alpha2.SwitchoverPhaseRecord{
		{Name: "provision", State: "Succeeded", Steps: []v1alpha2.SwitchoverStepRecord{step("Undone"), step("Undone")}},
		{Name: "prepare", State: "Succeeded", Steps: []v1alpha2.SwitchoverStepRecord{step("Undone"), step("Succeeded"), step("Skipped")}},
		{Name: "verify", State: "Succeeded", Steps: []v1alpha2.SwitchoverStepRecord{step("Succeeded"), step("Skipped")}},
		{Name: "restore", State: "Failed", Steps: []v1alpha2.SwitchoverStepRecord{step("Undone"), step("Failed")}},
	}
	want := map[string][2]string{"provision": {"off", "Undone"}, "prepare": {"warn", "Rolled back"}, "verify": {"ok", "Succeeded"}, "restore": {"fail", "Failed"}}
	for _, p := range s.Phases() {
		if got := [2]string{p.Tone(), p.Word()}; got != want[p.Name] {
			t.Errorf("phase %s shows %v, not %v", p.Name, got, want[p.Name])
		}
	}
}
