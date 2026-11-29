package serve

import (
	"os"
	"path/filepath"
	"testing"
)

// copy-tool copies a tool's directory out of its image into the step's empty directory: files with their modes,
// directories and symbolic links as they are, so a relocated interpreter finds its libraries beside it.
func TestCopyToolCopiesADirectoryWithModesAndLinks(t *testing.T) {
	from, to := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(from, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(from, "lib", "python"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "bin", "python3.15"), []byte("#!interpreter"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "lib", "python", "os.py"), []byte("module"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("python3.15", filepath.Join(from, "bin", "python3")); err != nil {
		t.Fatal(err)
	}
	if err := copyTool([]string{from, to}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(to, "bin", "python3"))
	if err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("the interpreter through its link: %v %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(to, "bin", "python3")); err != nil || target != "python3.15" {
		t.Fatalf("link %q %v", target, err)
	}
	if b, err := os.ReadFile(filepath.Join(to, "lib", "python", "os.py")); err != nil || string(b) != "module" {
		t.Fatalf("%q %v", b, err)
	}
	if err := copyTool([]string{filepath.Join(from, "bin", "python3.15"), t.TempDir()}); err == nil {
		t.Fatal("copied a file as a tool's directory")
	}
	if err := copyTool([]string{from}); err == nil {
		t.Fatal("copied without a destination")
	}
}
