package procedure

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func digest(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func TestCompileSelectsTheRegisteredProcedureAndExpandsLiteralArguments(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"repos","namespace":"app","uid":"ds-1","generation":4},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"},"inputs":{"archive":{"apiVersion":"test/v1","kind":"Store","name":"media"}}}}`)
	proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":3},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"inputTypes":{"archive":{"apiVersion":"test/v1","kind":"Store"}},"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"parameters":{"skip":["--skip","large objects"]},"actions":{"capture":[{"outputs":{"id":{"type":"string","file":"/work/id"}}}],"restore":[{"bind":"writer","exec":["tool","--id=$(point.outputs.id)","$(parameters.skip[*])"],"env":{"DB":"$(target.database)"}}]}}}`)
	input := launch{Version: 1, RunID: "retry-1", Phase: "restore", Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Binding: "writer", Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))}, Scalars: map[string]string{"point.outputs.id": "id $(target.database)", "target.database": "shop"}}
	step, err := input.compile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(step.Argv, []string{"tool", "--id=id $(target.database)", "--skip", "large objects"}) || step.Env["DB"] != "shop" || step.DataSetUID != "ds-1" || step.ProcedureGeneration != 3 {
		t.Fatalf("%+v", step)
	}
	for _, change := range []func(*launch){func(l *launch) { l.Binding = "reader" }, func(l *launch) { l.Runtime.Name = "other" }, func(l *launch) { l.Scalars = nil }, func(l *launch) { l.Index = 2 }, func(l *launch) { l.DataSet = json.RawMessage(`{}`) }} {
		bad := input
		change(&bad)
		if _, err := bad.compile(); err == nil {
			t.Fatal("invalid binding accepted")
		}
	}
}

// An action may declare which lines of its tool's standard error mean which class of the failure catalog; only a class a
// procedure may declare and a pattern that compiles are accepted.
func TestAnActionDeclaresItsToolsFailures(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
	withFailures := func(failures string) launch {
		proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"actions":{"restore":[{"exec":["tool"],"failures":` + failures + `}]}}}`)
		return launch{Version: 1, RunID: "r", Phase: "restore", Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))}}
	}
	step, err := withFailures(`[{"class":"AuthenticationFailed","pattern":"password authentication failed"}]`).compile()
	if err != nil || len(step.Failures) != 1 || step.Failures[0].Class != "AuthenticationFailed" {
		t.Fatalf("%+v %v", step.Failures, err)
	}
	for _, bad := range []string{
		`[{"class":"OutOfMemory","pattern":"x"}]`,           // the platform's own class
		`[{"class":"Nonsense","pattern":"x"}]`,              // not in the catalog
		`[{"class":"AuthenticationFailed","pattern":"(x"}]`, // no expression
		`[{"class":"AuthenticationFailed","pattern":""}]`,   // matches every line
	} {
		if _, err := withFailures(bad).compile(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// A point an earlier release froze names the API group it had then: its digest-pinned DataSet and procedure are
// identified by kind and version, so the point restores; another version does not.
func TestAFrozenRegistrationOfAnEarlierGroupCompiles(t *testing.T) {
	for gv, ok := range map[string]bool{"backup.earlier.example/v1alpha2": true, "backup.earlier.example/v1alpha1": false} {
		t.Run(gv, func(t *testing.T) {
			ds := json.RawMessage(`{"apiVersion":"` + gv + `","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
			proc := json.RawMessage(`{"apiVersion":"` + gv + `","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"actions":{"restore":[{"exec":["tool"]}]}}}`)
			input := launch{Version: 1, RunID: "earlier", Phase: "restore", Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))}}
			if _, err := input.compile(); (err == nil) != ok {
				t.Fatalf("compile of a registration frozen as %s: %v", gv, err)
			}
		})
	}
}

// An action's stdout may name a file of /work in every phase but prepare; the step carries it, apart from a point file.
func TestAnActionsStdoutMayNameAWorkFile(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
	withStdout := func(phase, stdout string) launch {
		proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"artifacts":{"dump":{"path":"/point/dump"}},"actions":{"` + phase + `":[{"exec":["tool"],"stdout":` + stdout + `}]}}}`)
		return launch{Version: 1, RunID: "r", Phase: phase, Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))}}
	}
	for _, phase := range []string{"capture", "restore", "verify"} {
		step, err := withStdout(phase, `{"file":"/work/target.list"}`).compile()
		if err != nil || step.StdoutFile != "/work/target.list" || step.Stdout != "" {
			t.Fatalf("%s: %+v %v", phase, step, err)
		}
	}
	for name, l := range map[string]launch{
		"point file":        withStdout("verify", `{"file":"/point/dump"}`),
		"file and discard":  withStdout("verify", `{"file":"/work/x","discard":true}`),
		"file and artifact": withStdout("capture", `{"file":"/work/x","artifact":"dump"}`),
		"prepare":           withStdout("prepare", `{"file":"/work/x"}`),
	} {
		if _, err := l.compile(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A restore, verify or into step reads an artifact on its standard input, partly when it declares so; a capture step
// reads none, since the artifacts are what the capture writes.
func TestARestoreStepReadsAnArtifactAndACaptureStepNone(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
	withStdin := func(phase, stdin string) launch {
		proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"artifacts":{"dump":{"path":"/point/dump"}},"actions":{"` + phase + `":[{"exec":["tool"],"stdin":` + stdin + `}]}}}`)
		bytes := int64(4)
		return launch{Version: 1, RunID: "r", Phase: phase, Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))},
			Inputs: map[string]fileEvidence{"dump": {Bytes: &bytes, Digest: digest([]byte("dump"))}}}
	}
	step, err := withStdin("verify", `{"artifact":"dump","partial":true}`).compile()
	if err != nil || step.Stdin == nil || step.Stdin.Path != "/point/dump" || !step.StdinPartial {
		t.Fatalf("%+v %v", step, err)
	}
	if step, err = withStdin("restore", `{"artifact":"dump"}`).compile(); err != nil || step.StdinPartial {
		t.Fatalf("%+v %v", step, err)
	}
	if _, err := withStdin("capture", `{"artifact":"dump"}`).compile(); err == nil {
		t.Fatal("a capture step read an artifact")
	}
}

// A directory artifact's capture step writes a directory and a later step reads one: both steps know it.
func TestAStepOfADirectoryArtifactKnowsItIsOne(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
	proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"artifacts":{"repo":{"path":"/point/repo","directory":true}},"actions":{"capture":[{"exec":["tool"],"stdout":{"artifact":"repo"}}],"restore":[{"exec":["tool"],"stdin":{"artifact":"repo"}}]}}}`)
	bytes := int64(1024)
	l := launch{Version: 1, RunID: "r", Phase: "capture", Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))},
		Inputs: map[string]fileEvidence{"repo": {Bytes: &bytes, Digest: digest([]byte("listing"))}}}
	step, err := l.compile()
	if err != nil || step.Stdout != "/point/repo" || !step.StdoutDirectory {
		t.Fatalf("%+v %v", step, err)
	}
	l.Phase = "restore"
	if step, err = l.compile(); err != nil || step.Stdin == nil || !step.Stdin.Directory {
		t.Fatalf("%+v %v", step, err)
	}
}

// An into step reads the Restore that runs it as $(restore.namespace) and $(restore.name), which stay the same when a
// person makes a failed Restore anew, so a step can recognise what an earlier attempt of the same
// request wrote; no step of another phase reads them.
func TestAnIntoStepReadsTheRestoresNamespaceAndName(t *testing.T) {
	ds := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"DataSet","metadata":{"name":"db","namespace":"app","uid":"ds-1","generation":1},"spec":{"subjectRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"server"},"procedureRef":{"kind":"BackupProcedure","name":"native"}}}`)
	proc := json.RawMessage(`{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"BackupProcedure","metadata":{"name":"native","namespace":"app","uid":"proc-1","generation":1},"spec":{"subjectTypes":[{"apiVersion":"apps/v1","kind":"StatefulSet"}],"runtimeRef":{"kind":"BackupRuntime","name":"tools"},"actions":{"restore":[{"exec":["tool","--by=$(restore.name)"]}],"into":[{"exec":["tool","--by=$(restore.namespace)/$(restore.name)"],"env":{"BY":"$(restore.name)"}}]}}}`)
	scalars := map[string]string{"restore.namespace": "app", "restore.name": "move-1"}
	into := launch{Version: 1, RunID: "r", Phase: "into", Index: 1, Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: digest([]byte("image"))}, Scalars: scalars}
	step, err := into.compile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(step.Argv, []string{"tool", "--by=app/move-1"}) || step.Env["BY"] != "move-1" {
		t.Fatalf("%+v", step)
	}
	restore := into
	restore.Phase = "restore"
	if _, err := restore.compile(); err == nil {
		t.Fatal("a restore step read the Restore's name")
	}
	// no Restore replaces what its store holds: an into step that asks whether it does is refused
	replacing := into
	replacing.Procedure = json.RawMessage(strings.Replace(string(proc), `"--by=$(restore.namespace)/$(restore.name)"`, `"--replace=$(restore.replace)"`, 1))
	replacing.Scalars = map[string]string{"restore.namespace": "app", "restore.name": "move-1", "restore.replace": "false"}
	if _, err := replacing.compile(); err == nil {
		t.Fatal("an into step read $(restore.replace)")
	}
}
