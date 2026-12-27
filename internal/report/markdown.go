package report

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// cell writes a value of the cluster so that it stays in its place in the Markdown.
func cell(s string) string {
	return strings.NewReplacer("\r", " ", "\n", " ", "|", `\|`, "<", "&lt;", "`", "'").Replace(s)
}

// Markdown is the report for people; it says what the JSON says.
func (r Report) Markdown() string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	scope := "all namespaces"
	if r.Scope.Namespace != "" {
		scope = "namespace " + r.Scope.Namespace
	}
	line("# Protection report of cluster %s", cell(r.Cluster))
	line("")
	line("- Generated: %s", r.GeneratedAt.Format(time.RFC3339))
	line("- Scope: registered data sets of %s", cell(scope))
	line("- Program: yoink %s, format %s", cell(r.Program), r.SchemaVersion)
	line("- Data sets: %d compliant, %d non-compliant, %d with insufficient data, %d not assessed",
		r.Summary.Compliant, r.Summary.NonCompliant, r.Summary.InsufficientData, r.Summary.NotAssessed)
	for _, d := range r.DataSets {
		line("\n## %s/%s: %s", cell(d.Namespace), cell(d.Name), d.Status)
		line("\n| Control | Status | Reason |\n| --- | --- | --- |")
		for _, c := range d.Controls {
			line("| %s | %s | %s |", c.ID, c.Status, cell(c.Reason))
		}
		line("\nEvidence:\n")
		for _, c := range d.Controls {
			// one JSON object per control keeps every field, and escapes the values
			data, _ := json.Marshal(c.Evidence)
			line("- %s: `%s`", c.ID, strings.ReplaceAll(string(data), "`", "'"))
		}
	}
	if len(r.NotAssessed) > 0 {
		line("\n## Not assessed\n")
		for _, s := range r.NotAssessed {
			line("- %s/%s: %s", cell(s.Namespace), cell(s.Name), cell(s.Reason))
		}
	}
	line("\n## Sources\n")
	for _, s := range r.Sources {
		if s.Error == "" {
			line("- %s: read", s.Name)
		} else {
			line("- %s: not read: %s", s.Name, cell(s.Error))
		}
	}
	return b.String()
}
