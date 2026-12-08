package postgres_test

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/chart"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// TestTheTutorialsSnippetsAreTheProcedures: every block of chart values in docs/write-a-procedure.md is part of
// the recipe postgres as it is, so the tutorial teaches the procedure that is tested and never one of its own. A block may
// leave keys of a mapping out; whatever it holds, lists whole, equals the procedure's. The blocks build each entry
// piece by piece into a whole resource once the blocks before and after it fill in the rest: together they are resources the CRDs admit.
func TestTheTutorialsSnippetsAreTheProcedures(t *testing.T) {
	raw, err := os.ReadFile(recipe.Path("postgres"))
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	tutorial, err := os.ReadFile("../../docs/write-a-procedure.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(tutorial), "```yaml\n")[1:]
	if len(blocks) < 8 {
		t.Fatalf("the tutorial holds %d blocks of values", len(blocks))
	}
	// the blocks together, in their order, are the resources the tutorial builds piece by piece
	var whole any = map[string]any{}
	for i, block := range blocks {
		block, _, _ = strings.Cut(block, "```")
		var snippet map[string]any
		if err := yaml.Unmarshal([]byte(block), &snippet); err != nil {
			t.Fatalf("block %d: %v", i+1, err)
		}
		if _, ok := snippet["procedureCatalog"]; !ok || len(snippet) != 1 {
			t.Errorf("block %d is no part of procedureCatalog", i+1)
		}
		if diff := missing("", snippet, values); diff != "" {
			t.Errorf("block %d is not what the recipe postgres holds: %s", i+1, diff)
		}
		whole = merged(whole, snippet)
	}
	raw, err = yaml.Marshal(whole)
	if err != nil {
		t.Fatal(err)
	}
	objs, err := chart.Catalog(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		raw, err := json.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(o.GetKind()+" "+o.GetName(), func(t *testing.T) { recipe.Admitted(t, o.GetKind(), raw) })
	}
}

// merged is base with over's keys, a mapping merged into base's mapping of the same key and anything else replacing it.
func merged(base, over any) any {
	b, okB := base.(map[string]any)
	o, okO := over.(map[string]any)
	if !okB || !okO {
		return over
	}
	out := map[string]any{}
	for k, v := range b {
		out[k] = v
	}
	for k, v := range o {
		out[k] = merged(out[k], v)
	}
	return out
}

// missing says where part is not within whole, or nothing: a mapping's keys are all within the whole's mapping, and
// anything else is equal, except that a list's mappings may leave keys out too.
func missing(path string, part, whole any) string {
	switch p := part.(type) {
	case map[string]any:
		w, ok := whole.(map[string]any)
		if !ok {
			return path + " is no mapping there"
		}
		for key, value := range p {
			other, ok := w[key]
			if !ok {
				return path + "." + key + " is not there"
			}
			if diff := missing(path+"."+key, value, other); diff != "" {
				return diff
			}
		}
		return ""
	case []any:
		w, ok := whole.([]any)
		if !ok || len(w) != len(p) {
			return path + " is another list there"
		}
		for i := range p {
			if diff := missing(fmt.Sprintf("%s[%d]", path, i), p[i], w[i]); diff != "" {
				return diff
			}
		}
		return ""
	}
	if !reflect.DeepEqual(part, whole) {
		return fmt.Sprintf("%s is %v there", path, whole)
	}
	return ""
}
