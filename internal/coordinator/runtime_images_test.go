package coordinator

import (
	"runtime"
	"strings"
	"testing"
)

// A run records the runtime images its frozen catalog names, so the platform can tell which images its point needs a
// recovery bundle to hold (bundle.go).
func TestARunRecordsTheRuntimeImagesItFroze(t *testing.T) {
	e := newEnv(t)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	want := RuntimeImage{Digest: "sha256:" + strings.Repeat("e", 64), Platform: "linux/" + runtime.GOARCH}
	if len(s.RuntimeImages) != 1 || s.RuntimeImages[0] != want {
		t.Fatalf("runtimeImages = %+v, want [%+v]", s.RuntimeImages, want)
	}
}

// A run records which generation of its procedure it froze, so a later replacement of that generation knows the points
// it takes over (replacements.go).
func TestARunRecordsTheProcedureGenerationItFroze(t *testing.T) {
	e := newEnv(t)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if s.Procedure == nil || s.Procedure.Kind != "ClusterBackupProcedure" || s.Procedure.Name != "postgres" || s.Procedure.UID == "" ||
		s.Procedure.Generation < 1 || !strings.HasPrefix(s.Procedure.Digest, "sha256:") {
		t.Fatalf("procedure = %+v", s.Procedure)
	}
}

// A run records which runtimes its frozen catalog names, with the image each froze, so a later runtime that replaces an
// image takes over only the points of that runtime, not every point that shares its image (replacements.go).
func TestARunRecordsTheRuntimesItFroze(t *testing.T) {
	e := newEnv(t)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	s := e.status()
	if len(s.Runtimes) != 1 || s.Runtimes[0].Kind == "" || s.Runtimes[0].Name == "" ||
		s.Runtimes[0].Digest != "sha256:"+strings.Repeat("e", 64) {
		t.Fatalf("runtimes = %+v", s.Runtimes)
	}
}
