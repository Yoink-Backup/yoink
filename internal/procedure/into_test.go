package procedure

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

// An into step restores a point into an existing store: it reads the point like a restore step and writes into the
// store through a grant on the target as admission found it (intoBindings, from: target), never the target profile's
// bindings or scalars.
func TestAnIntoStepCompilesWithItsGrantOnTheTarget(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "ClusterBackupRuntime", "name": "tools"}
	load := map[string]any{"bind": "writer", "exec": []string{"pg_restore", "--no-owner"}, "stdin": map[string]string{"artifact": "dump"}}
	spec := map[string]any{
		"actions": map[string]any{
			"capture": []any{map[string]any{"exec": []string{"dump"}, "stdout": map[string]string{"artifact": "dump"}}},
			"restore": []any{map[string]any{"exec": []string{"load"}}}, "verify": []any{map[string]any{"exec": []string{"check"}}},
			"into": []any{load},
		},
		"artifacts":        map[string]any{"dump": map[string]string{"type": "file", "path": "/point/dump"}},
		"intoBindings":     map[string]any{"writer": map[string]string{"from": "target", "grantRef": "owner-writer", "configRef": "libpq"}},
		"targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref,
	}
	ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "ClusterBackupProcedure", "name": "db"}})
	target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
	rt := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": map[string]string{"digest": digest([]byte("rt")), "platform": "linux/" + runtime.GOARCH}})
	point := "sha256:" + strings.Repeat("6", 64)
	evidence := map[string]any{"dump": map[string]any{"bytes": 10, "digest": "sha256:" + strings.Repeat("7", 64)}}
	prepare := func(spec map[string]any, request map[string]any) (Step, error) {
		catalog, _ := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds,
			"procedure": obj("ClusterBackupProcedure", "db", "", spec), "targetProfile": target, "runtimes": []any{rt}})
		req, _ := json.Marshal(request)
		raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
		if err != nil {
			return Step{}, err
		}
		return Inspect(raw, pin)
	}
	request := map[string]any{"runID": "run", "phase": "into", "stepIndex": 1, "timeout": "30s", "recoveryPointID": point,
		"inheritEnv": []string{"PGHOST"}, "fileEvidence": evidence}
	step, err := prepare(spec, request)
	if err != nil {
		t.Fatal(err)
	}
	if step.Phase != "into" || step.Grant.From != "target" || step.Grant.GrantRef != "owner-writer" || step.RecoveryPointID != point || step.Stdin == nil {
		t.Fatalf("prepared %+v", step)
	}
	for name, change := range map[string]func(spec map[string]any, request map[string]any){
		"no point":        func(_, r map[string]any) { delete(r, "recoveryPointID") },
		"a target scalar": func(_, r map[string]any) { r["scalars"] = map[string]string{"target.database": "x"} },
		"a recipient": func(_, r map[string]any) {
			r["secretRecipient"] = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
		},
		"a binding of the store": func(s, _ map[string]any) {
			s["intoBindings"] = map[string]any{"writer": map[string]string{"from": "subjectRef", "grantRef": "owner-writer", "configRef": "libpq"}}
		},
		"a prepare binding": func(s, _ map[string]any) { s["prepareBindings"], s["intoBindings"] = s["intoBindings"], nil },
		"an output": func(s, _ map[string]any) {
			s["actions"].(map[string]any)["into"] = []any{map[string]any{"bind": "writer", "exec": []string{"x"}, "stdout": map[string]string{"artifact": "dump"}}}
		},
	} {
		raw, _ := json.Marshal(spec)
		var changed map[string]any
		_ = json.Unmarshal(raw, &changed)
		r := map[string]any{}
		for k, v := range request {
			r[k] = v
		}
		change(changed, r)
		if _, err := prepare(changed, r); err == nil {
			t.Fatalf("%s: prepared", name)
		}
	}
	// a capture step never reads a target's grant
	raw, _ := json.Marshal(spec)
	var capture map[string]any
	_ = json.Unmarshal(raw, &capture)
	capture["captureBindings"] = capture["intoBindings"]
	capture["actions"].(map[string]any)["capture"] = []any{map[string]any{"bind": "writer", "exec": []string{"dump"}, "stdout": map[string]string{"artifact": "dump"}}}
	if _, err := prepare(capture, map[string]any{"runID": "run", "phase": "capture", "stepIndex": 1, "timeout": "30s", "inheritEnv": []string{"PGHOST"}}); err == nil {
		t.Fatal("a capture step bound the target")
	}
}
