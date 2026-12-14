package failure

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// Every class the platform or a procedure can report has plain words and a next step, so the console, the CLI and the
// MCP server never show a class they cannot explain.
func TestEveryClassIsExplainedInPlainWords(t *testing.T) {
	name := regexp.MustCompile(`^[A-Z][A-Za-z]+$`)
	for _, c := range Classes() {
		e, ok := Explain(c)
		if !ok || !name.MatchString(string(c)) || !strings.HasSuffix(e.Summary, ".") || !strings.HasSuffix(e.Action, ".") {
			t.Errorf("%s: %+v", c, e)
		}
		if !Known(string(c)) {
			t.Errorf("%s is not known", c)
		}
	}
	for _, c := range []Class{Timeout, OutOfMemory, Evicted, ImageUnavailable, QuotaExceeded, VerifyMismatch, InputMissing, ToolFailed, TargetNotIsolated, AuthenticationFailed, SourceUnreachable, SourceBusy} {
		if !Known(string(c)) {
			t.Errorf("%s is missing", c)
		}
	}
	if Known("Nonsense") || Known("") {
		t.Fatal("an unknown class is known")
	}
	if _, ok := Explain("Nonsense"); ok {
		t.Fatal("an unknown class is explained")
	}
}

// Only the classes a tool's own words can tell apart may be declared by a procedure; the platform's own come from what
// Kubernetes and the platform observed.
func TestAProcedureDeclaresOnlyToolClasses(t *testing.T) {
	if !Declarable(string(AuthenticationFailed)) || !Declarable(string(SourceBusy)) || Declarable(string(OutOfMemory)) || Declarable(string(TargetNotIsolated)) || Declarable(string(Timeout)) || Declarable("Nonsense") {
		t.Fatal("declarable classes")
	}
}

// A classed error keeps its message and its class through wrapping; an error nobody classed has none.
func TestAClassTravelsWithItsError(t *testing.T) {
	err := fmt.Errorf("capture step 1: %w", Classed(VerifyMismatch, errors.New("input file digest mismatch")))
	if ClassOf(err) != VerifyMismatch || err.Error() != "capture step 1: input file digest mismatch" {
		t.Fatalf("%v: %q", err, ClassOf(err))
	}
	if ClassOf(errors.New("plain")) != "" || ClassOf(nil) != "" || Classed(Timeout, nil) != nil {
		t.Fatal("an unclassed error has no class")
	}
}

// Only the classes that say nothing of the data or the procedure are transient.
func TestTransientClasses(t *testing.T) {
	for _, c := range Classes() {
		want := c == Evicted || c == ImageUnavailable || c == SourceUnreachable || c == SourceBusy || c == Unschedulable
		if Transient(c) != want {
			t.Errorf("Transient(%s) = %v, want %v", c, Transient(c), want)
		}
	}
	if Transient("Unknown") {
		t.Error("an unknown class is transient")
	}
}
