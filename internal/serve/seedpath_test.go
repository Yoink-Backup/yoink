package serve

import (
	"os"
	"path/filepath"
	"testing"
)

// seed-path copies a directory of the step's own image into the empty directory the step then writes in its place:
// files with their modes, directories and symbolic links as they are, so the step finds what its image holds there.
func TestSeedPathCopiesADirectoryWithModesAndLinks(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(from, "initializers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "boot.rb"), []byte("require"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "initializers", "run"), []byte("#!sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("boot.rb", filepath.Join(from, "setup.rb")); err != nil {
		t.Fatal(err)
	}
	if err := seedPath([]string{from, to}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(to, "initializers", "run")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("an executable: %v %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(to, "setup.rb")); err != nil || target != "boot.rb" {
		t.Fatalf("link %q %v", target, err)
	}
	if b, err := os.ReadFile(filepath.Join(to, "boot.rb")); err != nil || string(b) != "require" {
		t.Fatalf("%q %v", b, err)
	}
	if err := seedPath([]string{filepath.Join(from, "boot.rb"), t.TempDir()}); err == nil {
		t.Fatal("seeded from a file")
	}
	if err := seedPath([]string{from}); err == nil {
		t.Fatal("seeded without a destination")
	}
}

// A file or directory of the image that the step's user cannot read is one the step could not read in place either:
// the seed leaves it out instead of failing (infra's first seeded capture, 2026-11-29: Toolbox's database.yml, which
// the step renders from its template anyway).
func TestSeedPathLeavesOutWhatTheStepsUserCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	from, to := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(from, "gitlab.yml"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "database.yml"), []byte("secret"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(from, "private"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(from, "private"), 0o700) })
	if err := seedPath([]string{from, to}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(to, "gitlab.yml")); err != nil || string(b) != "ok" {
		t.Fatalf("%q %v", b, err)
	}
	for _, name := range []string{"database.yml", "private"} {
		if _, err := os.Lstat(filepath.Join(to, name)); !os.IsNotExist(err) {
			t.Fatalf("%s seeded although unreadable: %v", name, err)
		}
	}
}
