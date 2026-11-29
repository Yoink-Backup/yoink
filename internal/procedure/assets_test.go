package procedure

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func TestFrozenRuntimeAndRecoveryBinding(t *testing.T) {
	// a point frozen its catalog under the API's group then; one an earlier release froze names the group it had then,
	// and the digest pins it, so its kind and version identify it
	for _, gv := range []string{api.Group + "/" + api.Version, "backup.earlier.example/" + api.Version} {
		t.Run(gv, func(t *testing.T) { frozenRuntimeAndRecoveryBinding(t, gv) })
	}
}

func frozenRuntimeAndRecoveryBinding(t *testing.T, gv string) {
	image := digest([]byte("approved image"))
	resource := func(kind, name, namespace string, spec any) json.RawMessage {
		b, err := json.Marshal(map[string]any{"apiVersion": gv, "kind": kind, "metadata": map[string]any{"uid": "id-" + name, "name": name, "generation": 2, "namespace": namespace}, "spec": spec})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	runtimeAsset := func(ns, pin string) json.RawMessage {
		return resource("BackupRuntime", "tools", ns, map[string]any{"image": map[string]any{"digest": pin, "platform": "linux/" + runtime.GOARCH}})
	}
	target := func(name, scope, binding string) json.RawMessage {
		return resource("RecoveryTargetProfile", name, scope, map[string]any{"isolation": "private", "storage": map[string]string{"encryption": "required", "lifetime": "request"}, "bindings": map[string]any{binding: map[string]string{"from": "database.writer"}, "database": map[string]string{"from": "database.name"}}})
	}
	subject := map[string]string{"kind": "ConfigMap", "apiVersion": "v1"}
	ds := resource("DataSet", "shop", "app", map[string]any{"subjectRef": map[string]string{"apiVersion": "v1", "kind": "ConfigMap", "name": "subject"}, "procedureRef": map[string]string{"kind": "BackupProcedure", "name": "restore"}})
	proc := resource("BackupProcedure", "restore", "app", map[string]any{"subjectTypes": []any{subject}, "targetProfileRef": "private", "runtimeRef": map[string]string{"kind": "BackupRuntime", "name": "tools"}, "actions": map[string]any{"restore": []any{map[string]any{"bind": "targetWriter", "exec": []string{"tool", "$(target.database)"}}}}})
	input := launch{Version: 2, Phase: "restore", Index: 1, RunID: "test-run", Timeout: "5s", DataSet: ds, Procedure: proc, Runtime: runtimeSelection{Kind: "BackupRuntime", Name: "tools", Digest: image}, Binding: "targetWriter", Scalars: map[string]string{"target.database": "empty"}, RuntimeResource: runtimeAsset("app", image), TargetProfile: target("private", "app", "targetWriter")}
	s, err := input.compile()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*launch){
		"missing runtime":        func(l *launch) { l.RuntimeResource = nil },
		"missing target":         func(l *launch) { l.TargetProfile = nil },
		"wrong digest":           func(l *launch) { l.RuntimeResource = runtimeAsset("app", digest(nil)) },
		"cross-namespace image":  func(l *launch) { l.RuntimeResource = runtimeAsset("other", image) },
		"wrong profile":          func(l *launch) { l.TargetProfile = target("other", "app", "targetWriter") },
		"cross-namespace target": func(l *launch) { l.TargetProfile = target("private", "other", "targetWriter") },
		"unknown binding":        func(l *launch) { l.TargetProfile = target("private", "app", "otherWriter") },
		"downgrade":              func(l *launch) { l.Version = 1 },
		"another API version": func(l *launch) {
			l.RuntimeResource = json.RawMessage(strings.Replace(string(l.RuntimeResource), "/"+api.Version, "/v1alpha1", 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := input
			change(&bad)
			if _, err := bad.compile(); err == nil {
				t.Fatal("accepted mismatched assets")
			}
		})
	}
}
