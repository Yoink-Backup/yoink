package switchover

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// valuesPlan is a plan whose steps set an action's parameters: a list whose items the action restricts, a string it
// restricts, and waits on conditions of kinds the platform declares (DataSet, Restore), of a kind the files declare
// without conditions, and of a kind nothing declares.
const valuesPlan = `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: shell}
spec:
  image:
    platform: linux/amd64
    digest: sha256:0000000000000000000000000000000000000000000000000000000000000002
    sources: [{registry: docker.io/library/busybox}]
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBindingFormat
metadata: {name: kubernetes-api}
spec: {}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: await}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    failOn: {type: list, default: [], enum: [pendingPrune, outOfSync]}
    health: {type: string, default: Healthy, enum: [Healthy, Degraded]}
  run: {exec: [/act, '$(parameters.failOn[*])', '$(parameters.health)']}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverAction
metadata: {name: wait-condition}
spec:
  runtimeRef: {kind: ClusterBackupRuntime, name: shell}
  parameters:
    resource: {type: string}
    condition: {type: string, default: Ready=True}
  bindings:
    api: {formatRef: kubernetes-api}
  waits: {resource: resource, condition: condition}
  run: {exec: [/wait, '$(parameters.resource)', '$(parameters.condition)']}
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: buckets.example.org}
spec:
  group: example.org
  names: {kind: Bucket, plural: buckets}
  scope: Cluster
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          properties:
            status: {type: object, properties: {phase: {type: string}}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: SwitchoverPlan
metadata: {name: values}
spec:
  mode: fresh
  source: {cluster: a}
  target: {cluster: b, apiBinding: targetApi}
  repositories: [{site: s, bucket: region-a/b}]
  bindings:
    - {name: targetApi, formatRef: kubernetes-api}
  phases:
    precheck:
      steps:
        - {name: good, type: action, actionRef: await, with: {failOn: [pendingPrune, outOfSync], health: Degraded}}
        - {name: bad-item, type: action, actionRef: await, with: {failOn: [pendingPrune, drifted]}}
        - {name: bad-string, type: action, actionRef: await, with: {health: Fine}}
    verify:
      steps:
        - {name: dataset-ready, type: action, actionRef: wait-condition, with: {resource: backup.yoink-backup.org/datasets}, bind: {api: targetApi}}
        - {name: dataset-bundle, type: action, actionRef: wait-condition, with: {resource: backup.yoink-backup.org/datasets, condition: RecoveryBundle=True}, bind: {api: targetApi}}
        - {name: dataset-field, type: action, actionRef: wait-condition, with: {resource: backup.yoink-backup.org/datasets, condition: ""}, bind: {api: targetApi}}
        - {name: restore-ready, type: action, actionRef: wait-condition, with: {resource: backup.yoink-backup.org/restores, condition: Ready=True}, bind: {api: targetApi}}
        - {name: restore-done, type: action, actionRef: wait-condition, with: {resource: backup.yoink-backup.org/restores, condition: Succeeded=True}, bind: {api: targetApi}}
        - {name: bucket-ready, type: action, actionRef: wait-condition, with: {resource: example.org/buckets}, bind: {api: targetApi}}
        - {name: deployment, type: action, actionRef: wait-condition, with: {resource: apps/deployments, condition: Available=True}, bind: {api: targetApi}}
`

// switchover plan refuses a parameter value the action does not take (#141): a value of a string parameter, or an
// item of a list, that is none of the parameter's enum. It refuses a wait on a condition the kind never sets, as
// its CRD declares (the platform's own CRDs name the conditions their controllers set; a CRD without status
// conditions sets none), and takes a wait on a kind it knows nothing of.
func TestThePlanRefusesValuesTheActionDoesNotTake(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(valuesPlan), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	problems := Validate(b)
	for _, want := range []string{
		"precheck.bad-item: parameter failOn of action await takes pendingPrune or outOfSync, not drifted",
		"precheck.bad-string: parameter health of action await takes Healthy or Degraded, not Fine",
		"verify.dataset-ready: waits on the condition Ready of backup.yoink-backup.org/datasets, which its kind never sets (it sets",
		"verify.restore-ready: waits on the condition Ready of backup.yoink-backup.org/restores, which its kind never sets (it sets Succeeded)",
		"verify.bucket-ready: waits on the condition Ready of example.org/buckets, whose kind reports no conditions",
	} {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
			t.Errorf("no problem says %q:\n%s", want, strings.Join(problems, "\n"))
		}
	}
	for _, fine := range []string{"precheck.good", "verify.dataset-bundle", "verify.dataset-field", "verify.restore-done", "verify.deployment"} {
		if i := slices.IndexFunc(problems, func(p string) bool { return strings.HasPrefix(p, fine+":") }); i >= 0 {
			t.Errorf("a problem of %s: %s", fine, problems[i])
		}
	}
}

// An action's own declaration is checked too: a default its enum does not take, an enum on a parameter that is no
// string or list, and a waits that names no string parameter.
func TestTheActionsOwnDeclarationIsChecked(t *testing.T) {
	b := engineBundle(t, enginePlan)
	a := b.Actions["touch"].DeepCopy()
	what := a.Spec.Parameters["what"]
	what.Enum = []v1alpha2.StringUpTo512{"first"}
	what.Default = &apiextensionsv1.JSON{Raw: []byte(`"second"`)}
	a.Spec.Parameters["what"] = what
	a.Spec.Parameters["flag"] = v1alpha2.SwitchoverActionParameter{Type: "bool", Enum: []v1alpha2.StringUpTo512{"true"}}
	a.Spec.Waits = &v1alpha2.SwitchoverActionWait{Resource: "what", Condition: "also"}
	got := ActionProblems(a)
	for _, want := range []string{
		"the default of parameter what is second, which it does not take (first)",
		"parameter flag is a bool, which names no values it takes",
		"waits names also, which is no string parameter of the action",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("no problem says %q: %q", want, got)
		}
	}
}

// The example plan's wait on a DataSet condition nothing sets is refused, as an exercise's plan was not.
func TestTheExamplePlansWaitOnADataSetConditionIsRefused(t *testing.T) {
	b, err := Load([]string{filepath.Join("testdata", "fresh", "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	step := &b.Plan.Spec.Phases.Provision.Steps[slices.IndexFunc(b.Plan.Spec.Phases.Provision.Steps, func(s v1alpha2.SwitchoverPlanStep) bool { return s.Name == "datasets-registered" })]
	step.With["condition"] = apiextensionsv1.JSON{Raw: []byte(`"Registered"`)}
	if problems := Validate(b); !slices.ContainsFunc(problems, func(p string) bool {
		return strings.HasPrefix(p, "provision.datasets-registered: waits on the condition Registered of backup.yoink-backup.org/datasets, which its kind never sets")
	}) {
		t.Fatalf("problems: %v", problems)
	}
}
