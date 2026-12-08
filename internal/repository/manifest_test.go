package repository_test

import (
	"encoding/json"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// TestAManifestNamesNoEngine: a manifest describes a procedure's point alike for every kind; it records no source engine
// or tool of one kind of store, and a manifest that still carries one reads as before.
func TestAManifestNamesNoEngine(t *testing.T) {
	raw, err := json.Marshal(repository.Manifest{Kind: repository.KindProcedure, DataSet: ds, Run: "20261124t101500z"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["engine"]; ok {
		t.Errorf("the manifest records an engine: %s", raw)
	}
	var m repository.Manifest
	if err := json.Unmarshal([]byte(`{"format":1,"kind":"procedure","engine":{"server":"17"},"run":"20261124t101500z"}`), &m); err != nil || m.Run != "20261124t101500z" {
		t.Fatalf("%+v %v", m, err)
	}
}
