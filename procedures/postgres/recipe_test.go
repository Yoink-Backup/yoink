package postgres_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// TestTheRuntimesEmbedTheProcedureScripts: the recipe's runtimes postgres-17 and python-3 declare the procedure's SQL
// and Python files, byte for byte the ones this directory holds and tests; after a change to a file, copy it into the
// recipe (deploy/charts/yoink/recipes/postgres.yaml). Each runs its project's own upstream image, pinned by digest.
func TestTheRuntimesEmbedTheProcedureScripts(t *testing.T) {
	held, err := filepath.Glob("*.[ps][yq]*")
	if err != nil {
		t.Fatal(err)
	}
	embedded := map[string]bool{}
	for name, project := range map[string]string{"postgres-17": "docker.io/library/postgres", "python-3": "docker.io/library/python"} {
		spec := recipe.Spec(t, "postgres", "ClusterBackupRuntime", name)
		files, _ := spec["files"].(map[string]any)
		items, _ := files["items"].(map[string]any)
		if len(items) == 0 || files["mountPath"] != "/procedure" {
			t.Errorf("runtime %s files %v", name, files)
		}
		for file, content := range items {
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if content != string(want) {
				t.Errorf("the recipe postgres embeds another %s than procedures/postgres holds", file)
			}
			embedded[file] = true
		}
		image, _ := spec["image"].(map[string]any)
		sources, _ := image["sources"].([]any)
		if len(sources) == 0 || sources[0].(map[string]any)["registry"] != project {
			t.Errorf("runtime %s runs %v, not its project's upstream image", name, sources)
		}
	}
	for _, file := range held {
		if (strings.HasSuffix(file, ".sql") || file == "bootstrap.py" || file == "compare.py") && !embedded[file] {
			t.Errorf("no runtime embeds procedures/postgres/%s", file)
		}
	}
}
