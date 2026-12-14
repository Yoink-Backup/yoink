package serve

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

func TestStepReportCarriesTheResultOrTheFailure(t *testing.T) {
	dir := t.TempDir()
	attempt, message := filepath.Join(dir, "attempt"), filepath.Join(dir, "termination-log")
	if err := os.Mkdir(attempt, 0o700); err != nil {
		t.Fatal(err)
	}
	result := `{"stepDigest":"sha256:aa","outputs":{"serverMajor":"17"}}`
	if err := os.WriteFile(filepath.Join(attempt, "result.json"), []byte(result), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeStepReport(attempt, message, nil); err != nil {
		t.Fatal(err)
	}
	var got api.StepReport
	raw, _ := os.ReadFile(message)
	if err := json.Unmarshal(raw, &got); err != nil || string(got.Result) != result || got.Error != "" {
		t.Fatalf("report %s: %v", raw, err)
	}
	if err := writeStepReport(attempt, message, failure.Classed(failure.ToolFailed, errors.New(strings.Repeat("x", 8000)))); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(message)
	got = api.StepReport{}
	if len(raw) > reportLimit || json.Unmarshal(raw, &got) != nil || got.Result != nil || got.Error == "" || got.Class != string(failure.ToolFailed) {
		t.Fatalf("failure report must stay valid and bounded and carry its class: %d bytes", len(raw))
	}
	big := `{"outputs":{"x":"` + strings.Repeat("y", reportLimit) + `"}}`
	if err := os.WriteFile(filepath.Join(attempt, "result.json"), []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeStepReport(attempt, message, nil); err == nil {
		t.Fatal("a result beyond the report limit must fail the step instead of being cut")
	}
}

func TestStepFailureSurvivesJSONEscapingAndUTF8Boundaries(t *testing.T) {
	for name, detail := range map[string]string{
		"escaped diagnostic":   strings.Repeat("<&>", 700),
		"multibyte diagnostic": strings.Repeat("界", 700),
	} {
		t.Run(name, func(t *testing.T) {
			message := filepath.Join(t.TempDir(), "termination-log")
			if err := writeStepReport("", message, failure.Classed(failure.ToolFailed, errors.New(detail))); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(message)
			if err != nil {
				t.Fatal(err)
			}
			var report api.StepReport
			if err := json.Unmarshal(raw, &report); err != nil {
				t.Fatal(err)
			}
			if len(raw) > reportLimit || report.Class != string(failure.ToolFailed) || report.Error == "" || !strings.HasPrefix(detail, report.Error) {
				t.Fatalf("invalid failure report: %d bytes, class %q, original error prefix %t", len(raw), report.Class, strings.HasPrefix(detail, report.Error))
			}
		})
	}
}

// A list step that fails leaves why and its class in its container's termination message, where the coordinator reads
// the class of a list Job whose report never ran; one that has no termination message writes none.
func TestAFailedListStepReportsItsFailure(t *testing.T) {
	message := filepath.Join(t.TempDir(), "termination-log")
	if err := os.WriteFile(message, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(listPlanEnv, `{"exec": ["/nonexistent/tool"]}`)
	if err := listStep(t.Context(), nil, io.Discard, message); err == nil {
		t.Fatal("a step without a file passed")
	}
	var report api.StepReport
	raw, _ := os.ReadFile(message)
	if err := json.Unmarshal(raw, &report); err != nil || !strings.Contains(report.Error, "no file") {
		t.Fatalf("report %s: %v", raw, err)
	}
	missing := filepath.Join(t.TempDir(), "termination-log")
	if err := listStep(t.Context(), nil, io.Discard, missing); err == nil {
		t.Fatal("a step without a file passed")
	}
	if _, err := os.Stat(missing); err == nil {
		t.Fatal("a step wrote a termination message its container does not have")
	}
}
