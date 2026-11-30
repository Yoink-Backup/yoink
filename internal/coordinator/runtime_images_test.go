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
