package procedure

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestPrepareStepSelectsFrozenDeclarations(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := func(kind string) map[string]string { return map[string]string{"kind": kind, "name": "tools"} }
	rt := func(kind, ns string) any {
		return obj(kind, "tools", ns, map[string]any{"image": map[string]string{"digest": digest([]byte(kind)), "platform": "linux/" + runtime.GOARCH}})
	}
	local, global := rt("BackupRuntime", "shop"), rt("ClusterBackupRuntime", "")
	actions := map[string]any{"capture": []any{map[string]any{"exec": []string{"dump"}}}, "restore": []any{map[string]any{"exec": []string{"load"}, "runtimeRef": ref("ClusterBackupRuntime"), "bind": "writer"}}, "verify": []any{map[string]any{"exec": []string{"check"}}}}
	proc := obj("BackupProcedure", "db", "shop", map[string]any{"actions": actions, "targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref("BackupRuntime")})
	ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "BackupProcedure", "name": "db"}})
	target := obj("RecoveryTargetProfile", "target", "shop", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}, "bindings": map[string]any{"writer": map[string]string{"from": "database.writer"}}})
	catalog := map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{global, local}}
	marshal := func(v any) []byte {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct{ phase, exe, kind string }{{"capture", "dump", "BackupRuntime"}, {"restore", "load", "ClusterBackupRuntime"}, {"verify", "check", "BackupRuntime"}} {
		req := map[string]any{"runID": "test-run", "phase": tc.phase, "stepIndex": 1, "timeout": "30s"}
		b := marshal(catalog)
		raw, pin, err := Prepare(b, digest(b), marshal(req), nil)
		if err != nil {
			t.Fatal(err)
		}
		step, err := Inspect(raw, pin)
		if err != nil || step.Argv[0] != tc.exe || step.RuntimeDigest != digest([]byte(tc.kind)) {
			t.Fatalf("unexpected %s selection: %+v %v", tc.phase, step, err)
		}
	}
	req := map[string]any{"runID": "test-run", "phase": "capture", "stepIndex": 1, "timeout": "30s"}
	b := marshal(catalog)
	if _, _, err := Prepare(b, digest(nil), marshal(req), nil); err == nil {
		t.Fatal("accepted wrong catalog pin")
	}
	for _, k := range []string{"binding", "exec", "runtime", "targetProfile", "procedure", "version"} {
		req[k] = "override"
		if _, _, err := Prepare(b, digest(b), marshal(req), nil); err == nil {
			t.Fatal("accepted request field", k)
		}
		delete(req, k)
	}
	for _, rts := range [][]any{{global}, {local, local}, {rt("BackupRuntime", "other")}, {nil}} {
		catalog["runtimes"] = rts
		b := marshal(catalog)
		if _, _, err := Prepare(b, digest(b), marshal(req), nil); err == nil {
			t.Fatal("accepted missing, ambiguous or invalid runtime")
		}
	}
}

// A step's declared resources travel with the frozen procedure into the step document, so the Job and the dispatcher
// see the sizes the catalog froze; a step without them leaves the coordinator's default, and an invalid declaration
// prepares no step.
func TestPreparedStepsCarryTheirDeclaredResources(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "ClusterBackupRuntime", "name": "tools"}
	sized := map[string]any{"requests": map[string]string{"cpu": "100m", "memory": "256Mi"}, "limits": map[string]string{"cpu": "1", "memory": "768Mi"}}
	actions := map[string]any{
		"capture": []any{map[string]any{"exec": []string{"dump"}, "resources": sized}},
		"restore": []any{map[string]any{"exec": []string{"load"}}},
		"verify":  []any{map[string]any{"exec": []string{"check"}, "resources": map[string]any{"limits": map[string]string{"memory": "1Gi"}}}},
	}
	proc := obj("ClusterBackupProcedure", "db", "", map[string]any{"actions": actions, "targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref})
	ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "ClusterBackupProcedure", "name": "db"}})
	target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
	rt := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": map[string]string{"digest": digest([]byte("rt")), "platform": "linux/" + runtime.GOARCH}})
	b, err := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{rt}})
	if err != nil {
		t.Fatal(err)
	}
	prepare := func(phase string) (Step, error) {
		req, _ := json.Marshal(map[string]any{"runID": "run", "phase": phase, "stepIndex": 1, "timeout": "30s"})
		raw, pin, err := Prepare(b, digest(b), req, nil)
		if err != nil {
			return Step{}, err
		}
		return Inspect(raw, pin)
	}
	capture, err := prepare("capture")
	if err != nil {
		t.Fatal(err)
	}
	if capture.Resources == nil || capture.Resources.Limits["memory"] != "768Mi" || capture.Resources.Requests["cpu"] != "100m" {
		t.Fatalf("capture step lost its declared resources: %+v", capture.Resources)
	}
	restore, err := prepare("restore")
	if err != nil || restore.Resources != nil {
		t.Fatalf("a step without resources must keep the default: %+v %v", restore.Resources, err)
	}
	if _, err := prepare("verify"); err == nil {
		t.Fatal("prepared a step whose resources lack a CPU limit")
	}
}

// A prepare step compiles from the frozen procedure's prepare phase with its prepare binding's grant, its secret
// outputs and the run's recipient, which the request pins in the step document; it takes no target scalar, no stream of
// the point and no capture binding.
func TestAPrepareStepCompilesWithItsGrantSecretOutputsAndRecipient(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "BackupRuntime", "name": "tools"}
	unseal := map[string]any{"bind": "seal", "exec": []string{"sh", "-ec", "decrypt"}, "outputs": map[string]any{"sealKey": map[string]string{"type": "secret", "file": "/work/seal-key"}}}
	spec := map[string]any{
		"actions": map[string]any{
			"prepare": []any{unseal},
			"capture": []any{map[string]any{"exec": []string{"dump"}}}, "restore": []any{map[string]any{"exec": []string{"load"}}}, "verify": []any{map[string]any{"exec": []string{"check"}}},
		},
		"prepareBindings":  map[string]any{"seal": map[string]string{"from": "subjectRef", "grantRef": "key-reader", "configRef": "key-environment"}},
		"targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "StatefulSet", "apiVersion": "apps/v1"}}, "runtimeRef": ref,
	}
	ds := obj("DataSet", "store", "keys", map[string]any{"subjectRef": map[string]string{"kind": "StatefulSet", "apiVersion": "apps/v1", "name": "keys"}, "procedureRef": map[string]string{"kind": "BackupProcedure", "name": "store"}})
	target := obj("RecoveryTargetProfile", "target", "keys", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
	rt := obj("BackupRuntime", "tools", "keys", map[string]any{"image": map[string]string{"digest": digest([]byte("rt")), "platform": "linux/" + runtime.GOARCH}})
	recipient := "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
	prepare := func(spec map[string]any, request map[string]any) (Step, error) {
		catalog, _ := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds,
			"procedure": obj("BackupProcedure", "store", "keys", spec), "targetProfile": target, "runtimes": []any{rt}})
		req, _ := json.Marshal(request)
		raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
		if err != nil {
			return Step{}, err
		}
		return Inspect(raw, pin)
	}
	request := map[string]any{"runID": "run", "phase": "prepare", "stepIndex": 1, "timeout": "30s", "recoveryPointID": "sha256:" + strings.Repeat("5", 64),
		"inheritEnv": []string{"CIPHERTEXT"}, "secretRecipient": recipient}
	step, err := prepare(spec, request)
	if err != nil {
		t.Fatal(err)
	}
	if step.Phase != "prepare" || step.Grant.GrantRef != "key-reader" || step.SecretOutputs["sealKey"] != "/work/seal-key" || step.SecretRecipient != recipient {
		t.Fatalf("prepared %+v", step)
	}
	// a secret output can be the step's standard output instead of a file
	{
		s, _ := json.Marshal(spec)
		var printed map[string]any
		_ = json.Unmarshal(s, &printed)
		printed["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"decrypt"}, "outputs": map[string]any{
			"sealKey": map[string]any{"type": "secret", "stdout": true}, "keyID": map[string]any{"type": "secret", "file": "/work/key-id"}}}}
		step, err := prepare(printed, request)
		if err != nil {
			t.Fatal(err)
		}
		if step.StdoutSecret != "sealKey" || len(step.SecretOutputs) != 1 || step.SecretOutputs["keyID"] != "/work/key-id" || step.Stdout != "" {
			t.Fatalf("prepared %+v", step)
		}
	}
	// an argument naming a variable of the step's environment stays for the runner, which substitutes it
	{
		s, _ := json.Marshal(spec)
		var named map[string]any
		_ = json.Unmarshal(s, &named)
		named["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"decrypt", "$(env.KEY_ID)", "region=$(env.REGION)"},
			"outputs": map[string]any{"sealKey": map[string]any{"type": "secret", "stdout": true}}}}
		step, err := prepare(named, request)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(step.Argv, []string{"decrypt", "$(env.KEY_ID)", "region=$(env.REGION)"}) {
			t.Fatalf("prepared %q", step.Argv)
		}
	}
	for name, change := range map[string]func(spec map[string]any, request map[string]any){
		"no recipient":    func(_, r map[string]any) { delete(r, "secretRecipient") },
		"a target scalar": func(_, r map[string]any) { r["scalars"] = map[string]string{"target.database": "x"} },
		"a capture binding": func(s, _ map[string]any) {
			s["captureBindings"], s["prepareBindings"] = s["prepareBindings"], nil
		},
		"a stream": func(s, _ map[string]any) {
			s["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"x"}, "stdout": map[string]any{"discard": true}}}
		},
		"two outputs from standard output": func(s, _ map[string]any) {
			s["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"x"}, "outputs": map[string]any{
				"a": map[string]any{"type": "secret", "stdout": true}, "b": map[string]any{"type": "secret", "stdout": true}}}}
		},
		"an output from a file and standard output": func(s, _ map[string]any) {
			s["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"x"}, "outputs": map[string]any{
				"a": map[string]any{"type": "secret", "stdout": true, "file": "/work/a"}}}}
		},
		"a string output": func(s, _ map[string]any) {
			s["actions"].(map[string]any)["prepare"] = []any{map[string]any{"bind": "seal", "exec": []string{"x"}, "outputs": map[string]any{"id": map[string]string{"type": "string", "file": "/work/id"}}}}
		},
	} {
		s, _ := json.Marshal(spec)
		var changed map[string]any
		_ = json.Unmarshal(s, &changed)
		r := map[string]any{}
		for k, v := range request {
			r[k] = v
		}
		change(changed, r)
		if _, err := prepare(changed, r); err == nil {
			t.Fatalf("%s: prepared", name)
		}
	}
	// a capture step's secret output is refused: only a prepare step hands key material to a target
	capture := map[string]any{"runID": "run", "phase": "capture", "stepIndex": 1, "timeout": "30s"}
	s, _ := json.Marshal(spec)
	var withSecret map[string]any
	_ = json.Unmarshal(s, &withSecret)
	withSecret["actions"].(map[string]any)["capture"] = []any{map[string]any{"exec": []string{"dump"}, "outputs": map[string]any{"k": map[string]string{"type": "secret", "file": "/work/k"}}}}
	if _, err := prepare(withSecret, capture); err == nil {
		t.Fatal("a capture step had a secret output")
	}
}

// A step's declared writable directories travel with the frozen procedure into the step document; one in the step
// runner's directories, a relative or an unclean one prepares no step.
func TestAStepCarriesTheDirectoriesItsToolWrites(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "ClusterBackupRuntime", "name": "tools"}
	prepare := func(paths []string) (Step, error) {
		actions := map[string]any{
			"capture": []any{map[string]any{"exec": []string{"dump"}, "writablePaths": paths}},
			"restore": []any{map[string]any{"exec": []string{"load"}}}, "verify": []any{map[string]any{"exec": []string{"check"}}},
		}
		proc := obj("ClusterBackupProcedure", "db", "", map[string]any{"actions": actions, "targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref})
		ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "ClusterBackupProcedure", "name": "db"}})
		target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
		rt := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": map[string]string{"digest": digest([]byte("rt")), "platform": "linux/" + runtime.GOARCH}})
		catalog, _ := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{rt}})
		req, _ := json.Marshal(map[string]any{"runID": "run", "phase": "capture", "stepIndex": 1, "timeout": "30s"})
		raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
		if err != nil {
			return Step{}, err
		}
		return Inspect(raw, pin)
	}
	step, err := prepare([]string{"/srv/gitlab/config", "/home/git"})
	if err != nil || strings.Join(step.WritablePaths, ",") != "/srv/gitlab/config,/home/git" {
		t.Fatalf("%v %v", step.WritablePaths, err)
	}
	for _, bad := range [][]string{{"/work/x"}, {"/tmp"}, {"relative"}, {"/a/../b"}, {"/x", "/x"}, {"/bindings/b"}} {
		if _, err := prepare(bad); err == nil {
			t.Fatalf("%v prepared", bad)
		}
	}
}

// A writable directory may start as a copy of what the step's own image holds there (seedFromImage): the seeded
// directories travel into the step document, and one that is no writable directory of the step prepares no step.
func TestAStepCarriesTheWritableDirectoriesItsImageSeeds(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "ClusterBackupRuntime", "name": "tools"}
	prepare := func(writable, seeded []string) (Step, error) {
		actions := map[string]any{
			"capture": []any{map[string]any{"exec": []string{"dump"}, "writablePaths": writable, "seedFromImage": seeded}},
			"restore": []any{map[string]any{"exec": []string{"load"}}}, "verify": []any{map[string]any{"exec": []string{"check"}}},
		}
		proc := obj("ClusterBackupProcedure", "db", "", map[string]any{"actions": actions, "targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref})
		ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "ClusterBackupProcedure", "name": "db"}})
		target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
		rt := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": map[string]string{"digest": digest([]byte("rt")), "platform": "linux/" + runtime.GOARCH}})
		catalog, _ := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{rt}})
		req, _ := json.Marshal(map[string]any{"runID": "run", "phase": "capture", "stepIndex": 1, "timeout": "30s"})
		raw, pin, err := Prepare(catalog, digest(catalog), req, nil)
		if err != nil {
			return Step{}, err
		}
		return Inspect(raw, pin)
	}
	step, err := prepare([]string{"/srv/gitlab/config", "/home/git"}, []string{"/srv/gitlab/config"})
	if err != nil || strings.Join(step.SeedFromImage, ",") != "/srv/gitlab/config" {
		t.Fatalf("%v %v", step.SeedFromImage, err)
	}
	if step, err := prepare([]string{"/home/git"}, nil); err != nil || len(step.SeedFromImage) != 0 {
		t.Fatalf("an unseeded step: %v %v", step.SeedFromImage, err)
	}
	for _, bad := range [][]string{{"/elsewhere"}, {"/home/git", "/home/git"}} {
		if _, err := prepare([]string{"/home/git"}, bad); err == nil {
			t.Fatalf("seeded %v prepared", bad)
		}
	}
}

// A procedure with a versionedObjectSet artifact prepares its steps: the set's inventory is a point file its capture
// writes, and the set itself is the seal's (worker/objectset.go).
func TestAProcedureWithAnObjectSetPreparesItsSteps(t *testing.T) {
	obj := func(kind, name, ns string, spec any) map[string]any {
		return map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": 1}, "spec": spec}
	}
	ref := map[string]string{"kind": "BackupRuntime", "name": "tools"}
	rt := obj("BackupRuntime", "tools", "shop", map[string]any{"image": map[string]string{"digest": digest([]byte("tools")), "platform": "linux/" + runtime.GOARCH}})
	proc := obj("BackupProcedure", "blobs", "shop", map[string]any{
		"actions": map[string]any{
			"capture": []any{map[string]any{"exec": []string{"index"}, "bind": "sourceBucket"}},
			"restore": []any{map[string]any{"exec": []string{"load"}}}, "verify": []any{map[string]any{"exec": []string{"check"}}},
		},
		"captureBindings":  map[string]any{"sourceBucket": map[string]string{"from": "inputs.blobs", "grantRef": "read-object-versions", "configRef": "s3-reader"}},
		"inputTypes":       map[string]any{"blobs": map[string]string{"apiVersion": "platform.example/v1", "kind": "Bucket"}},
		"artifacts":        map[string]any{"blobs": map[string]string{"type": "versionedObjectSet", "inventory": "/point/objects.json", "source": "blobs"}},
		"targetProfileRef": "target", "subjectTypes": []any{map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref,
	})
	ds := obj("DataSet", "orders", "shop", map[string]any{
		"subjectRef": map[string]string{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"}, "procedureRef": map[string]string{"kind": "BackupProcedure", "name": "blobs"},
		"inputs": map[string]any{"blobs": map[string]string{"apiVersion": "platform.example/v1", "kind": "Bucket", "name": "blobs"}},
	})
	target := obj("RecoveryTargetProfile", "target", "shop", map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}})
	b, err := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds, "procedure": proc, "targetProfile": target, "runtimes": []any{rt}})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(map[string]any{"runID": "test-run", "phase": "capture", "stepIndex": 1, "timeout": "30s"})
	raw, pin, err := Prepare(b, digest(b), req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if step, err := Inspect(raw, pin); err != nil || step.Argv[0] != "index" || step.Grant.GrantRef != "read-object-versions" {
		t.Fatalf("%+v %v", step, err)
	}
}

// A replacement runs in place of a frozen runtime only as that runtime's own declaration (same kind, name and
// namespace) listing the frozen image in spec.replaces, and the document records which image it replaced.
func TestPrepareRunsOnlyADeclaredReplacement(t *testing.T) {
	frozenDigest, fixedDigest := digest([]byte("frozen")), digest([]byte("fixed"))
	obj := func(kind, name, ns string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": ns, "uid": "uid-" + name, "generation": int64(1)}, "spec": spec}}
	}
	image := func(d string) map[string]any {
		return map[string]any{"digest": d, "platform": "linux/" + runtime.GOARCH}
	}
	frozen := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": image(frozenDigest)})
	ref := map[string]any{"kind": "ClusterBackupRuntime", "name": "tools"}
	proc := obj("ClusterBackupProcedure", "db", "", map[string]any{"actions": map[string]any{"capture": []any{map[string]any{"exec": []any{"dump"}}},
		"restore": []any{map[string]any{"exec": []any{"load"}}}, "verify": []any{map[string]any{"exec": []any{"check"}}}},
		"targetProfileRef": "target", "subjectTypes": []any{map[string]any{"kind": "ConfigMap", "apiVersion": "v1"}}, "runtimeRef": ref})
	ds := obj("DataSet", "orders", "shop", map[string]any{"subjectRef": map[string]any{"kind": "ConfigMap", "apiVersion": "v1", "name": "orders"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "db"}})
	target := obj("ClusterRecoveryTargetProfile", "target", "", map[string]any{"isolation": "private", "storage": map[string]any{"encryption": "required", "lifetime": "request"}})
	b, _ := json.Marshal(map[string]any{"version": 1, "cluster": "east", "subjectUID": "source-uid", "dataSet": ds.Object, "procedure": proc.Object,
		"targetProfile": target.Object, "runtimes": []any{frozen.Object}})
	req, _ := json.Marshal(map[string]any{"runID": "test-run", "phase": "verify", "stepIndex": 1, "timeout": "30s"})
	declared := obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": image(fixedDigest), "replaces": []any{map[string]any{"digest": frozenDigest, "reason": "a fix"}}})
	declared.SetResourceVersion("4711")
	declared.Object["status"] = map[string]any{"observed": true}
	raw, pin, err := Prepare(b, digest(b), req, map[ReplacementKey]Replacement{{Kind: "ClusterBackupRuntime", Name: "tools", Digest: frozenDigest}: {Runtime: declared, Reason: "a fix"}})
	if err != nil {
		t.Fatal(err)
	}
	step, err := Inspect(raw, pin)
	if replaced, _ := Replaced(raw); err != nil || step.RuntimeDigest != fixedDigest || replaced != frozenDigest {
		t.Fatalf("the declared replacement runs and is recorded: %+v %s %v", step, replaced, err)
	}
	if strings.Contains(string(raw), "4711") || strings.Contains(string(raw), "observed") {
		t.Fatal("the replacement enters the plan as a catalog projects it, without the live object's volatile fields")
	}
	for name, other := range map[string]*unstructured.Unstructured{
		"undeclared":  obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": image(fixedDigest)}),
		"another one": obj("ClusterBackupRuntime", "other", "", map[string]any{"image": image(fixedDigest), "replaces": []any{map[string]any{"digest": frozenDigest}}}),
		"the same":    obj("ClusterBackupRuntime", "tools", "", map[string]any{"image": image(frozenDigest), "replaces": []any{map[string]any{"digest": frozenDigest}}}),
	} {
		if _, _, err := Prepare(b, digest(b), req, map[ReplacementKey]Replacement{{Kind: "ClusterBackupRuntime", Name: "tools", Digest: frozenDigest}: {Runtime: other}}); err == nil {
			t.Fatalf("a replacement that is %s runs", name)
		}
	}
}
