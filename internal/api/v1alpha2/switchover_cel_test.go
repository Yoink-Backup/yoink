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
		{strings.Replace(strings.Replace(strings.Replace(fresh, "mode: fresh", "mode: adopt", 1), "cluster: cluster-b", "cluster: cluster-a", 1),
			"    rollback:\n", "    reset:\n      steps: []\n    rollback:\n", 1), "Only a fresh switchover resets its target for a rerun"},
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

// A step marked as a check changes nothing, as the API server checks it: a data, backup, confirm or reset step and a procedure
// step of the action restore are never a check, and a readOnly action has no undo.
func TestACheckChangesNothing(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_switchoverplans.yaml")
	plan := func(step string) string {
		return `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: move}
spec:
  mode: fresh
  source: {cluster: a}
  target: {cluster: b}
  repositories: [{site: s, bucket: region/bucket}]
  phases:
    verify:
      steps:
        - ` + step + `
`
	}
	for _, step := range []string{
		"{name: x, type: action, actionRef: smoke-http, kind: check}",
		"{name: x, type: procedure, dataSet: a/b, action: verify, kind: check}",
		"{name: x, type: procedure, dataSet: a/b, action: compare, kind: check}",
		"{name: x, type: data, kind: change}",
	} {
		if err := validate(t, v, s, plan(step)); err != "" {
			t.Errorf("%s: %s", step, err)
		}
	}
	for step, want := range map[string]string{
		"{name: x, type: data, kind: check}":                                     "A data, backup, confirm or reset step changes something",
		"{name: x, type: confirm, message: go, kind: check}":                     "A data, backup, confirm or reset step changes something",
		"{name: x, type: reset, kind: check}":                                    "A data, backup, confirm or reset step changes something",
		"{name: x, type: procedure, dataSet: a/b, action: restore, kind: check}": "A procedure step of the action restore changes the target",
	} {
		if err := validate(t, v, s, plan(step)); !strings.Contains(err, want) {
			t.Errorf("%s: %q", step, err)
		}
	}

	v, s = validator(t, "backup.yoink-backup.org_switchoveractions.yaml")
	action := `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: probe}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  run: {exec: [/probe]}
  readOnly: true
`
	if err := validate(t, v, s, action); err != "" {
		t.Errorf("a readOnly action: %s", err)
	}
	if err := validate(t, v, s, action+"  undo: {exec: [/undo]}\n"); !strings.Contains(err, "A readOnly action changes nothing: it has no undo") {
		t.Errorf("a readOnly action with an undo: %q", err)
	}
}
