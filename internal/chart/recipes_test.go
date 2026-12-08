package chart

import (
	"bytes"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// recipeFile is one recipe of the chart (recipes/<name>.yaml): the recipes it requires and its procedure catalog.
type recipeFile struct {
	Requires         []string                             `json:"requires"`
	ProcedureCatalog map[string]map[string]map[string]any `json:"procedureCatalog"`
}

// chartRecipes are the recipes the chart holds, by name, read from chart/recipes.
func chartRecipes(t *testing.T, chart string) map[string]recipeFile {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(chart, "recipes", "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]recipeFile{}
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var r recipeFile
		if err := yaml.UnmarshalStrict(raw, &r); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		out[strings.TrimSuffix(filepath.Base(path), ".yaml")] = r
	}
	return out
}

// valuesRecipes are the recipes the chart's values.yaml names, with whether each is enabled.
func valuesRecipes(t *testing.T, chart string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(chart, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Recipes map[string]struct {
			Enabled bool `json:"enabled"`
		} `json:"recipes"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for name, r := range values.Recipes {
		out[name] = r.Enabled
	}
	return out
}

// withoutRecipes are the sets that disable every recipe the chart's values name.
func withoutRecipes(t *testing.T) []string {
	t.Helper()
	var sets []string
	for _, name := range slices.Sorted(maps.Keys(valuesRecipes(t, chartDir))) {
		sets = append(sets, "recipes."+name+".enabled=false")
	}
	return sets
}

// entries are a recipe's catalog entries as "<kind> <name>".
func (r recipeFile) entries() []string {
	var out []string
	for section, named := range r.ProcedureCatalog {
		for name := range named {
			out = append(out, CatalogKinds[section]+" "+name)
		}
	}
	return out
}

// TestEveryRecipeIsAValueAndInstalledByDefault: every recipe the chart holds is a key of values.yaml's recipes,
// enabled, and every key names a recipe the chart holds; each requires only recipes the chart holds, and declares
// entries of the catalog's sections alone.
func TestEveryRecipeIsAValueAndInstalledByDefault(t *testing.T) {
	recipes, values := chartRecipes(t, chartDir), valuesRecipes(t, chartDir)
	if !slices.Equal(slices.Sorted(maps.Keys(recipes)), slices.Sorted(maps.Keys(values))) {
		t.Fatalf("the chart holds the recipes %v, its values name %v", slices.Sorted(maps.Keys(recipes)), slices.Sorted(maps.Keys(values)))
	}
	for name, r := range recipes {
		if !values[name] {
			t.Errorf("recipes.%s.enabled is not true by default", name)
		}
		for _, required := range r.Requires {
			if _, ok := recipes[required]; !ok {
				t.Errorf("the recipe %s requires %s, which the chart does not hold", name, required)
			}
		}
		for section := range r.ProcedureCatalog {
			if CatalogKinds[section] == "" {
				t.Errorf("the recipe %s declares procedureCatalog.%s, no section of the catalog", name, section)
			}
		}
	}
}

// TestNoTwoRecipesDeclareTheSameEntry: each catalog entry comes from one recipe, so that no recipe's order decides it.
func TestNoTwoRecipesDeclareTheSameEntry(t *testing.T) {
	from := map[string]string{}
	recipes := chartRecipes(t, chartDir)
	for _, name := range slices.Sorted(maps.Keys(recipes)) {
		for _, entry := range recipes[name].entries() {
			if other, ok := from[entry]; ok {
				t.Errorf("the recipes %s and %s both declare %s", other, name, entry)
			}
			from[entry] = name
		}
	}
}

// TestTheChartRendersEveryEnabledRecipesEntries: rendered with its defaults, the chart holds every entry of every
// recipe as an object of its section's kind.
func TestTheChartRendersEveryEnabledRecipesEntries(t *testing.T) {
	rendered := map[string]bool{}
	for _, o := range render(t) {
		rendered[o["kind"].(string)+" "+dig(o, "metadata", "name").(string)] = true
	}
	for name, r := range chartRecipes(t, chartDir) {
		for _, entry := range r.entries() {
			if !rendered[entry] {
				t.Errorf("the recipe %s's %s is not rendered", name, entry)
			}
		}
	}
}

// TestWithoutRecipesNothingNamesARecipesEntry: with every recipe disabled the chart renders, no object of a catalog
// kind among its objects, and no rendered value and no template names an entry a recipe declares: nothing of the
// platform relies on a recipe.
func TestWithoutRecipesNothingNamesARecipesEntry(t *testing.T) {
	names := map[string]string{}
	for recipe, r := range chartRecipes(t, chartDir) {
		for _, entry := range r.entries() {
			_, name, _ := strings.Cut(entry, " ")
			names[name] = recipe
		}
	}
	kinds := map[string]bool{}
	for _, kind := range CatalogKinds {
		kinds[kind] = true
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				walk(path+"."+k, e)
			}
		case []any:
			for _, e := range v {
				walk(path, e)
			}
		case string:
			if recipe, ok := names[v]; ok {
				t.Errorf("%s names %s of the recipe %s", path, v, recipe)
			}
		}
	}
	for _, o := range render(t, withoutRecipes(t)...) {
		ref := o["kind"].(string) + " " + dig(o, "metadata", "name").(string)
		if kinds[o["kind"].(string)] {
			t.Errorf("%s rendered without recipes", ref)
		}
		walk(ref, o)
	}
	err := fs.WalkDir(os.DirFS(chartDir), "templates", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(chartDir, path))
		for name, recipe := range names {
			if regexp.MustCompile(`(^|[^-.a-z0-9])` + regexp.QuoteMeta(name) + `($|[^-.a-z0-9])`).Match(raw) {
				t.Errorf("%s names %s of the recipe %s", path, name, recipe)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// testChart is a copy of the chart whose recipes are recipes alone, each recipes/<name>.yaml with its content, and
// whose values name exactly them, enabled.
func testChart(t *testing.T, recipes map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "yoink")
	if err := os.CopyFS(dir, os.DirFS(chartDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "recipes")); err != nil || os.Mkdir(filepath.Join(dir, "recipes"), 0o755) != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	head, rest, ok := bytes.Cut(raw, []byte("\nrecipes:\n"))
	if !ok {
		t.Fatal("values.yaml has no key recipes")
	}
	// the keys of recipes, up to the next key of the values
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\n') {
		_, rest, _ = bytes.Cut(rest, []byte("\n"))
	}
	keys := "\nrecipes:\n"
	for _, name := range slices.Sorted(maps.Keys(recipes)) {
		keys += "  " + name + ": {enabled: true}\n"
		if err := os.WriteFile(filepath.Join(dir, "recipes", name+".yaml"), []byte(recipes[name]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "values.yaml"), append(append(head, keys...), rest...), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// renderChart renders a chart as render does, and returns helm's error output when it fails.
func renderChart(t *testing.T, chart string, sets ...string) ([]object, string) {
	t.Helper()
	args := []string{"template", "yoink", chart, "-n", "yoink", "--kube-version", kubeVersion, "-f", chartDir + "/ci/example-values.yaml"}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	var stderr bytes.Buffer
	cmd := exec.Command(helm(t), args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, stderr.String()
	}
	var objects []object
	for _, doc := range strings.Split(string(out), "\n---") {
		var o object
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		if o != nil {
			objects = append(objects, o)
		}
	}
	return objects, ""
}

const (
	baseRecipe = `procedureCatalog:
  sharedRuntimes:
    shell:
      image: {platform: linux/amd64, digest: "sha256:1111111111111111111111111111111111111111111111111111111111111111", sources: [{registry: docker.io/library/busybox}, {recoveryBundle: true}]}
      files: {mountPath: /procedure, items: {a.sh: "echo a\n"}}
  sharedBindingFormats:
    plain:
      description: the recipe's
      env: {A: a}
`
	dependentRecipe = `requires: [base]
procedureCatalog:
  switchoverActions:
    say:
      description: says
      runtimeRef: {kind: ClusterBackupRuntime, name: shell}
      run: {exec: [sh, /procedure/a.sh]}
`
)

// TestAValuesEntryWinsOverARecipesKeyByKey: an entry of procedureCatalog of a recipe's entry's name changes that entry
// key by key, a map merged into the recipe's and anything else replacing it, false and empty values too; an entry of
// another name is added beside the recipe's; a disabled recipe renders none of its entries.
func TestAValuesEntryWinsOverARecipesKeyByKey(t *testing.T) {
	chart := testChart(t, map[string]string{"base": baseRecipe, "dependent": dependentRecipe})
	objects, failed := renderChart(t, chart,
		"procedureCatalog.sharedRuntimes.shell.image.platform=linux/arm64",
		"procedureCatalog.sharedRuntimes.shell.files.items.b\\.sh=echo b",
		"procedureCatalog.sharedBindingFormats.plain.description=",
		"procedureCatalog.sharedBindingFormats.own.env.B=b",
		"procedureCatalog.switchoverActions.say.run.exec={sh,-c,exit}")
	if failed != "" {
		t.Fatal(failed)
	}
	shell := named(t, objects, "ClusterBackupRuntime", "shell")
	if dig(shell, "spec", "image", "platform") != "linux/arm64" || dig(shell, "spec", "image", "sources", 0, "registry") != "docker.io/library/busybox" ||
		dig(shell, "spec", "files", "items", "a.sh") != "echo a\n" || dig(shell, "spec", "files", "items", "b.sh") != "echo b" {
		t.Errorf("runtime shell: %v", shell["spec"])
	}
	if plain := named(t, objects, "ClusterBindingFormat", "plain"); dig(plain, "spec", "description") != "" || dig(plain, "spec", "env", "A") != "a" {
		t.Errorf("format plain: %v", plain["spec"])
	}
	if own := named(t, objects, "ClusterBindingFormat", "own"); dig(own, "spec", "env", "B") != "b" {
		t.Errorf("format own: %v", own["spec"])
	}
	if say := named(t, objects, "SwitchoverAction", "say"); !slices.Equal(dig(say, "spec", "run", "exec").([]any), []any{"sh", "-c", "exit"}) {
		t.Errorf("action say: %v", say["spec"])
	}

	objects, failed = renderChart(t, chart, "recipes.dependent.enabled=false")
	if failed != "" {
		t.Fatal(failed)
	}
	for _, o := range objects {
		if o["kind"] == "SwitchoverAction" {
			t.Errorf("the disabled recipe's %v rendered", dig(o, "metadata", "name"))
		}
	}
}

// TestARecipeRequiresTheRecipesItNames: a recipe enabled without a recipe it requires fails the chart with both names,
// and so does an enabled recipe the chart does not hold.
func TestARecipeRequiresTheRecipesItNames(t *testing.T) {
	chart := testChart(t, map[string]string{"base": baseRecipe, "dependent": dependentRecipe})
	if _, failed := renderChart(t, chart, "recipes.base.enabled=false"); !strings.Contains(failed, "recipes.dependent") || !strings.Contains(failed, "recipes.base") {
		t.Fatalf("rendered, or failed otherwise: %s", failed)
	}
	if _, failed := renderChart(t, chart, "recipes.unknown.enabled=true"); !strings.Contains(failed, "recipes.unknown") {
		t.Fatalf("rendered, or failed otherwise: %s", failed)
	}
}
