package switchover

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The complete plan of docs/switchover.md loads and validates against the test actions, so the example stays a plan
// that runs as the program reads it.
func TestTheGuidesCompletePlanIsValid(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "switchover.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(raw), "### A complete plan")
	_, block, fenced := strings.Cut(section, "```yaml\n")
	plan, _, closed := strings.Cut(block, "```")
	if !ok || !fenced || !closed {
		t.Fatal("docs/switchover.md has no complete plan in a yaml block")
	}
	dir := t.TempDir()
	policy, err := os.ReadFile(filepath.Join("testdata", "fresh", "policy-hosting.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"plan.yaml": plan, "policy-hosting.yaml": string(policy)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b, err := Load([]string{filepath.Join(dir, "plan.yaml"), filepath.Join("testdata", "actions.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	if problems := Validate(b); len(problems) > 0 {
		t.Fatalf("the guide's plan cannot run: %v", problems)
	}
}
