// Package switchover_test holds the complete plan of the guide docs/how-to/switchover/write-a-plan.md to what the chart
// ships.
package switchover_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/switchover"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// block is the first yaml block below heading in text.
func block(t *testing.T, text, heading string) string {
	t.Helper()
	_, section, ok := strings.Cut(text, heading+"\n")
	_, rest, fenced := strings.Cut(section, "```yaml\n")
	body, _, closed := strings.Cut(rest, "```")
	if !ok || !fenced || !closed {
		t.Fatalf("docs/how-to/switchover/write-a-plan.md has no yaml block below %q", heading)
	}
	return body
}

// The guide's complete plan runs with the recipes the chart ships and the declarations the guide itself gives for what
// a hosting brings: nothing the example names is left for the reader to guess.
func TestTheGuidesCompletePlanRunsWithTheShippedRecipes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "how-to", "switchover", "write-a-plan.md"))
	if err != nil {
		t.Fatal(err)
	}
	guide, own := string(raw), "### What the complete plan needs of your hosting"
	_, afterOwn, _ := strings.Cut(guide, own+"\n")
	_, afterDeclarations, _ := strings.Cut(afterOwn, "```\n")
	dir := t.TempDir()
	files := map[string]string{
		"plan.yaml":           block(t, guide, "### A complete plan"),
		"own.yaml":            block(t, guide, own),
		"policy-hosting.yaml": block(t, own+"\n"+afterDeclarations, own),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	shipped := recipe.Manifests(t, dir, "kubernetes-api", "switchover-kubernetes", "switchover-crossplane")
	b, err := switchover.Load([]string{filepath.Join(dir, "plan.yaml"), filepath.Join(dir, "own.yaml"), shipped})
	if err != nil {
		t.Fatal(err)
	}
	if problems := switchover.Validate(b); len(problems) > 0 {
		t.Fatalf("the guide's plan cannot run: %v", problems)
	}
}
