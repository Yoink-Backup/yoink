package web

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRightHoldersAreOptionalButNeverMisread(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadRightHolders(filepath.Join(dir, "missing.json")); err != nil || len(got) != 0 {
		t.Errorf("a missing map: %v %v", got, err)
	}
	path := filepath.Join(dir, "holders.json")
	if err := os.WriteFile(path, []byte(`{"create backups.backup.yoink-backup.org":"backup-operators"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadRightHolders(path); err != nil || got["create backups.backup.yoink-backup.org"] != "backup-operators" {
		t.Errorf("a map: %v %v", got, err)
	}
	if err := os.WriteFile(path, []byte(`["backup-operators"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadRightHolders(path); err == nil {
		t.Error("a file that is no map was read")
	}
}
