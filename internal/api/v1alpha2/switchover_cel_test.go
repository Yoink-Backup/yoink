package v1alpha2_test

import (
	"os"
	"strings"
	"testing"
)

// A switchover plan's own rules: the example plans pass; a fresh plan with the source's cluster name or a freeze, an
// adopt plan with another cluster's name, and steps that lack what their type needs are refused with their message.
func TestTheRulesOfASwitchoverPlan(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_switchoverplans.yaml")
	for _, name := range []string{"fresh", "adopt"} {
		raw, err := os.ReadFile("../../switchover/testdata/" + name + "/plan.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if got := validate(t, v, s, string(raw)); got != "" {
			t.Fatalf("the %s example: %s", name, got)
		}
	}
	raw, err := os.ReadFile("../../switchover/testdata/fresh/plan.yaml")
	if err != nil {
		t.Fatal(err)
	}
	fresh := string(raw)
	for _, c := range []struct{ doc, message string }{
		{strings.Replace(fresh, "cluster: cluster-b", "cluster: cluster-a", 1), "its name differs from the source's"},
		{strings.Replace(fresh, "    activate:\n", "    freeze:\n      steps: []\n    activate:\n", 1), "A fresh switchover freezes nothing"},
		{strings.Replace(fresh, "mode: fresh", "mode: adopt", 1), "it takes the source's cluster name"},
		{strings.Replace(strings.Replace(strings.Replace(fresh, "mode: fresh", "mode: adopt", 1), "cluster: cluster-b", "cluster: cluster-a", 1),
			"    rollback:\n", "    discard:\n      steps: []\n    rollback:\n", 1), "Only a fresh switchover discards its target"},
		{strings.Replace(fresh, "          actionRef: forge-pipeline-await\n", "", 1), "An action step names its action"},
		{strings.Replace(fresh, "          action: compare\n", "", 1), "A procedure step names its data set and the procedure's action"},
		{strings.Replace(fresh, "          message: An exercise moves no traffic. Confirm to go on to the checks.\n", "", 1), "A confirm step says what the person confirms"},
		{strings.Replace(fresh, "        - name: shop-up\n", "        - name: apps-still-synced\n", 1), "Each step of a phase has a name of its own"},
	} {
		if got := validate(t, v, s, c.doc); !strings.Contains(got, c.message) {
			t.Errorf("want %q, got %q", c.message, got)
		}
	}
}

// A parameter names the values it takes only when it is a string or a list.
func TestOnlyAStringOrListParameterNamesItsValues(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_switchoveractions.yaml")
	action := `apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: a}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    mode: {type: %s, enum: ["true", "false"]}
  run: {exec: [/act]}
`
	for _, typ := range []string{"string", "list"} {
		if got := validate(t, v, s, strings.Replace(action, "%s", typ, 1)); got != "" {
			t.Errorf("a %s parameter with an enum: %s", typ, got)
		}
	}
	if got := validate(t, v, s, strings.Replace(action, "%s", "bool", 1)); !strings.Contains(got, "Only a string or a list parameter names the values it takes") {
		t.Errorf("a bool parameter with an enum: %q", got)
	}
}
