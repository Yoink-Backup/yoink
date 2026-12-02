package offline_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
)

// Off Linux the steps run the Linux binary a recovery bundle carries, checked against its bundle.json.
func TestAReplayOffLinuxRunsTheBundlesLinuxBinary(t *testing.T) {
	bundle, program := t.TempDir(), filepath.Join(t.TempDir(), "yoink")
	if err := os.WriteFile(program, []byte("the Linux build"), 0o700); err != nil {
		t.Fatal(err)
	}
	binary, err := runtimebundle.AddBinary(bundle, program, "linux/arm64")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtimebundle.Write(bundle, runtimebundle.Bundle{Version: 1, Cluster: "region-a", Created: time.Now(), Binary: binary}); err != nil {
		t.Fatal(err)
	}
	e := &offline.Env{Err: &bytes.Buffer{}}
	in := t.TempDir()
	got, clean, err := e.StepProgram("darwin", "", []string{t.TempDir(), bundle}, in)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(got); string(raw) != "the Linux build" || filepath.Dir(got) != in {
		t.Fatalf("%s: %q", got, raw)
	}
	again, cleanAgain, err := e.StepProgram("darwin", "", []string{bundle}, in)
	if err != nil || again == got {
		t.Fatalf("retry in the same directory: worker=%q, err=%v", again, err)
	}
	clean()
	if _, err := os.Stat(got); !os.IsNotExist(err) {
		t.Fatalf("finished replay left a worker: %v", err)
	}
	if raw, err := os.ReadFile(again); err != nil || string(raw) != "the Linux build" {
		t.Fatalf("cleaning one replay affected another: %q, %v", raw, err)
	}
	cleanAgain()
	// a blob that differs from bundle.json is refused
	blob := filepath.Join(bundle, "blobs", "sha256", strings.TrimPrefix(binary.Digest, "sha256:"))
	if err := os.WriteFile(blob, []byte("the Linux bulid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.StepProgram("darwin", "", []string{bundle}, t.TempDir()); err == nil {
		t.Fatal("a changed binary was taken")
	}
	// without a bundle that carries one, the person names it
	if _, _, err := e.StepProgram("darwin", "", nil, t.TempDir()); err == nil || !strings.Contains(err.Error(), "--worker") {
		t.Fatalf("%v", err)
	}
	named, cleanNamed, err := e.StepProgram("darwin", program, nil, t.TempDir())
	if err != nil || named != program {
		t.Fatalf("named worker=%q, err=%v", named, err)
	}
	cleanNamed()
	if _, err := os.Stat(program); err != nil {
		t.Fatalf("named worker after cleanup: %v", err)
	}
}
