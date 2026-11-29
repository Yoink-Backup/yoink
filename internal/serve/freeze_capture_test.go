package serve

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFrozenCatalogNeverReplacesOriginalFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "catalog")
	if err := publishFrozenDocument(target, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := publishFrozenDocument(target, []byte("different")); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(target)
	st, statErr := os.Stat(target)
	files, listErr := os.ReadDir(dir)
	if err != nil || statErr != nil || listErr != nil || string(raw) != "original" || st.Mode().Perm() != 0600 || len(files) != 1 {
		t.Fatal("snapshot was replaced, visible to other users or left incomplete")
	}
}
