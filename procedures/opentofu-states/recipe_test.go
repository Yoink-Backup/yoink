package opentofustates_test

import (
	"os"
	"testing"

	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// TestTheRuntimeEmbedsItsScript: the recipe's runtime opentofu-states declares tofu_states.py as its file, byte for
// byte the one this directory holds and tests, and runs the upstream Python image.
func TestTheRuntimeEmbedsItsScript(t *testing.T) {
	want, err := os.ReadFile("tofu_states.py")
	if err != nil {
		t.Fatal(err)
	}
	spec := recipe.Spec(t, "opentofu-states", "ClusterBackupRuntime", "opentofu-states")
	files, _ := spec["files"].(map[string]any)
	items, _ := files["items"].(map[string]any)
	if items["tofu_states.py"] != string(want) {
		t.Error("the recipe opentofu-states embeds another tofu_states.py than procedures/opentofu-states holds")
	}
	image, _ := spec["image"].(map[string]any)
	sources, _ := image["sources"].([]any)
	if len(sources) == 0 || sources[0].(map[string]any)["registry"] != "docker.io/library/python" {
		t.Errorf("the runtime runs %v", sources)
	}
}
