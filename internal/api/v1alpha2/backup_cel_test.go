package v1alpha2_test

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// A change test's Backup (trigger change-test) names the content digest it proves and the platform image its steps run
// with, and only such a Backup names one; once made, the change it proves stays what it is.
func TestOnlyAChangeTestsBackupNamesTheChangeItProves(t *testing.T) {
	v, s := validator(t, "backup.yoink-backup.org_backups.yaml")
	change := "  changeTest: {digest: sha256:" + strings.Repeat("a", 64) + ", stepImage: registry.example/yoink@sha256:" + strings.Repeat("b", 64) + "}\n"
	doc := func(spec string) string {
		return `
apiVersion: backup.yoink-backup.org/v1alpha2
kind: Backup
metadata: {name: orders-change-aaaaaaaaaa, namespace: shop}
spec:
  dataSetRef: {name: orders}
` + spec
	}
	for name, c := range map[string]struct {
		spec, message string
	}{
		"a change test":                      {"  trigger: change-test\n" + change, ""},
		"a request":                          {"  trigger: request\n", ""},
		"a change test that names no change": {"  trigger: change-test\n", "change test"},
		"a request that names a change":      {"  trigger: request\n" + change, "change test"},
		"a scheduled Backup naming a change": {"  trigger: schedule\n" + change, "change test"},
	} {
		t.Run(name, func(t *testing.T) {
			msg := validate(t, v, s, doc(c.spec))
			if c.message == "" && msg != "" || c.message != "" && !strings.Contains(msg, c.message) {
				t.Fatalf("got %q, want %q", msg, c.message)
			}
		})
	}
	parse := func(raw string) map[string]any {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(raw), &obj); err != nil {
			t.Fatal(err)
		}
		return obj
	}
	old := parse(doc("  trigger: change-test\n" + change))
	for name, c := range map[string]struct {
		spec    string
		refused bool
	}{
		"the same change":    {"  trigger: change-test\n" + change, false},
		"a stop added":       {"  trigger: change-test\n" + change + "  stop: {reason: superseded}\n", false},
		"another digest":     {"  trigger: change-test\n" + strings.Replace(change, "sha256:aaaa", "sha256:cccc", 1), true},
		"another step image": {"  trigger: change-test\n" + strings.Replace(change, "registry.example", "other.example", 1), true},
		"the change removed": {"  trigger: change-test\n", true},
	} {
		t.Run("update: "+name, func(t *testing.T) {
			errs, _ := v.Validate(t.Context(), field.NewPath(""), s, parse(doc(c.spec)), old, celconfig.RuntimeCELCostBudget)
			if c.refused != (len(errs) > 0 && strings.Contains(errs.ToAggregate().Error(), "does not change once it is made")) {
				t.Fatalf("refused %v, got %v", c.refused, errs)
			}
		})
	}
}
