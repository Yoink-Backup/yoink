package switchover

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// The built-in confirmations belong to the engine's phases alone: before the first step of freeze, retire and
// discard. A procedure step asks only when the plan says so (confirm), whatever its procedure's action is named, since
// the engine knows no procedure.
func TestTheBuiltInConfirmationsBelongToThePhasesAlone(t *testing.T) {
	procedure := v1alpha2.SwitchoverPlanStep{Name: "release-stores", Type: "procedure", Action: "release"}
	action := v1alpha2.SwitchoverPlanStep{Name: "touch", Type: "action"}
	for _, c := range []struct {
		phase string
		i     int
		step  v1alpha2.SwitchoverPlanStep
		want  bool
	}{
		{"freeze", 0, action, true}, {"retire", 0, action, true}, {"discard", 0, procedure, true},
		{"freeze", 1, action, false}, {"restore", 0, procedure, false}, {"restore", 2, procedure, false},
	} {
		if got := builtInConfirmation(c.phase, c.i); got != c.want {
			t.Errorf("%s step %d (%s %s): built-in %v, want %v", c.phase, c.i, c.step.Type, c.step.Action, got, c.want)
		}
	}
	for _, line := range BuiltInConfirmations {
		if line == "" || strings.Contains(line, "release") {
			t.Errorf("the report names a procedure's action among the built-in confirmations: %q", line)
		}
	}
}
