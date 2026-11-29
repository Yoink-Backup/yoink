package permissions

import (
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// chartRules is the chart's file of generated rules, relative to this package.
const chartRules = "../../deploy/charts/yoink/templates/_permissions.tpl"

// TestTheChartsRulesAreTheDeclaredOnes: the chart's roles take their rules from the declaration only, so they cannot
// drift from what the components' tests record. YOINK_UPDATE_CHART=1 rewrites the file.
func TestTheChartsRulesAreTheDeclaredOnes(t *testing.T) {
	want, err := ChartRules()
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("YOINK_UPDATE_CHART") == "1" {
		if err := os.WriteFile(chartRules, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(chartRules)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s is not the declaration's: run YOINK_UPDATE_CHART=1 go test ./internal/permissions", chartRules)
	}
}

// TestEveryRoleHasItsHelpers: every declared role has a template of its cluster and of its namespace rules, each a YAML
// list of the role's rules in declaration order.
func TestEveryRoleHasItsHelpers(t *testing.T) {
	roles, err := Roles()
	if err != nil {
		t.Fatal(err)
	}
	text, err := ChartRules()
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range roles {
		for scope, rules := range map[string][]Rule{"cluster": s.Cluster, "namespace": s.Namespace} {
			head := `{{- define "yoink.rules.` + name + `.` + scope + `" -}}` + "\n"
			start := strings.Index(string(text), head)
			if start < 0 {
				t.Fatalf("no template for %s %s", name, scope)
			}
			body := string(text)[start+len(head):]
			body = body[:strings.Index(body, "{{- end -}}")]
			var parsed []Rule
			if err := yaml.UnmarshalStrict([]byte(body), &parsed); err != nil {
				t.Fatalf("%s %s: %v", name, scope, err)
			}
			if len(parsed) != len(rules) {
				t.Fatalf("%s %s: %d rules, want %d", name, scope, len(parsed), len(rules))
			}
		}
	}
}
