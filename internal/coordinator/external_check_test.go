package coordinator

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// declared is a render's policy and procedure of external points, as CheckExternalPoints reads them.
func declared(change func(spec map[string]any)) []map[string]any {
	policy := snapshotPolicy()
	_ = unstructured.SetNestedField(policy.Object, "provider-restorer", "spec", "credentials", "restoreSecretRef", "name")
	_ = unstructured.SetNestedField(policy.Object, "network-1", "spec", "source", "network")
	_ = unstructured.SetNestedStringSlice(policy.Object, []string{"192.0.2.0/24"}, "spec", "copyAccess", "allowedAddresses")
	return []map[string]any{policy.Object, restorableProcedure(change).Object, providerRuntime().Object}
}

// A render's declarations of external points pass the checks the coordinator runs on them when it builds each action's
// Job: every step of every action, with the values its action gives it. A step the coordinator would refuse fails the
// render, naming the policy, the action and why, before any cluster runs it.
func TestTheCoordinatorsChecksOfExternalPointsRunOnARender(t *testing.T) {
	if err := CheckExternalPoints(declared(func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })); err != nil {
		t.Fatalf("a procedure the coordinator runs: %v", err)
	}
	for name, change := range map[string]func(spec map[string]any){
		"a list step that names another item": func(spec map[string]any) {
			listsCopyACLs(spec)
			list := spec["actions"].(map[string]any)["list"].([]any)
			list[len(list)-1].(map[string]any)["exec"] = []any{"cli", "acl", "list", "$(each.other.id)"}
		},
		"a list step that names a value of a restore": func(spec map[string]any) {
			list := spec["actions"].(map[string]any)["list"].([]any)
			list[0].(map[string]any)["exec"] = []any{"cli", "snapshot", "list", "$(copy.id)"}
		},
		"a restore step that names an output no point has": func(spec map[string]any) {
			restore := spec["actions"].(map[string]any)["restore"].([]any)
			restore[0].(map[string]any)["exec"] = []any{"cli", "snapshot", "restore", "$(point.outputs.nope)"}
		},
		"a restore step that names a run secret in an argument": func(spec map[string]any) {
			spec["externalPoints"].(map[string]any)["runSecrets"] = []any{"password"}
			restore := spec["actions"].(map[string]any)["restore"].([]any)
			restore[0].(map[string]any)["exec"] = []any{"cli", "snapshot", "restore", "--password=$(run.password)"}
		},
		"a release step that names a run secret": func(spec map[string]any) {
			spec["actions"].(map[string]any)["release"] = []any{map[string]any{"exec": []any{"cli", "delete", "$(copy.id)", "$(run.password)"}}}
		},
		"a verify step for each item": func(spec map[string]any) {
			verify := spec["actions"].(map[string]any)["verify"].([]any)
			verify[0].(map[string]any)["forEach"] = map[string]any{"from": "x.json", "as": "db"}
		},
		"a close step that names an output the copy has not": func(spec map[string]any) {
			closes(spec)
			spec["actions"].(map[string]any)["close"].([]any)[0].(map[string]any)["exec"] = []any{"cli", "close", "$(copy.outputs.nope)"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckExternalPoints(declared(change))
			if err == nil || !strings.Contains(err.Error(), "ExternalPointPolicy database-snapshots") {
				t.Fatalf("%s passed: %v", name, err)
			}
		})
	}
	// a policy whose procedure is not in the render is the cluster's to hold, and a render without policies has nothing
	objects := declared(nil)
	if err := CheckExternalPoints(objects[:1]); err != nil {
		t.Fatalf("a policy without its procedure in the render: %v", err)
	}
	if err := CheckExternalPoints(objects[1:]); err != nil {
		t.Fatalf("a render without policies: %v", err)
	}
}

// A step that runs a file under its runtime's files path runs one the runtime declares there: a name the runtime does
// not hold fails the render, naming the step, the file and the runtime, instead of a step whose tool finds no file.
func TestARenderedStepRunsOnlyFilesItsRuntimeHolds(t *testing.T) {
	withClient := func(file string) []map[string]any {
		objects := declared(func(spec map[string]any) {
			restore := spec["actions"].(map[string]any)["restore"].([]any)
			restore[1] = map[string]any{"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "client"}, "exec": []any{"python3", "-I", file, "$(copy.id)"}}
		})
		return append(objects, clientRuntime().Object)
	}
	if err := CheckExternalPoints(withClient("/client/client.py")); err != nil {
		t.Fatalf("a file the runtime holds: %v", err)
	}
	for _, file := range []string{"/client/other.py", "/client/sub/client.py"} {
		err := CheckExternalPoints(withClient(file))
		if err == nil || !strings.Contains(err.Error(), "restore step 2") || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "client") {
			t.Fatalf("%s: %v", file, err)
		}
	}
	// a runtime the render does not hold is the cluster's to check
	if err := CheckExternalPoints(withClient("/client/other.py")[:3]); err != nil {
		t.Fatalf("without the runtime: %v", err)
	}
}
