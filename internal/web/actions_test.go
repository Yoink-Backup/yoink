package web

import (
	"strings"
	"testing"
)

func TestTheCopyableCommandsQuoteWhatTheyCarry(t *testing.T) {
	hostile := "x\nEOF\nrm -rf / ;$(id)"
	if got := shellWord(hostile); !strings.HasPrefix(got, "'") || strings.Count(got, "'")%2 != 0 {
		t.Errorf("shell word %q", got)
	}
	if got := shellWord("sha256:" + strings.Repeat("a", 64)); strings.Contains(got, "'") {
		t.Errorf("a point ID needs no quotes: %q", got)
	}
	if got := mcpCall("stop_run", map[string]string{"run": hostile}); strings.Contains(got, "\n") || !strings.Contains(got, `\nEOF\n`) {
		t.Errorf("MCP arguments are JSON: %q", got)
	}
	yaml := toYAML(map[string]any{"spec": map[string]any{"reason": hostile}}, "")
	if strings.Count(yaml, "\n") != 2 || !strings.Contains(yaml, `"x\nEOF\nrm -rf / ;$(id)"`) {
		t.Errorf("a YAML value stays on its line: %q", yaml)
	}
}
