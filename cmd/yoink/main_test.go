package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/deploy"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/release"
	"github.com/Yoink-Backup/yoink/internal/serve"
)

// moduleRoot is the repository's root, from this package's directory, where the tests run.
var moduleRoot = filepath.Join("..", "..")

func execute(t *testing.T, built string, args ...string) (int, string, string) {
	t.Helper()
	previous := version
	version = built
	t.Cleanup(func() { version = previous })
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// refusingTransport counts and refuses every request that would leave the process.
type refusingTransport struct{ calls atomic.Int32 }

func (r *refusingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, errors.New("no network in this test")
}

func TestVersionPrintsOnlyTheVersionAndBuild(t *testing.T) {
	code, out, errs := execute(t, "0.1.0", "version")
	if code != 0 || errs != "" {
		t.Errorf("code %d, stderr %q", code, errs)
	}
	if !strings.HasPrefix(out, "yoink 0.1.0 (") || !strings.Contains(out, "backup format") || strings.Count(out, "\n") != 1 {
		t.Errorf("output %q", out)
	}
}

func TestVersionMakesNoNetworkCall(t *testing.T) {
	transport := &refusingTransport{}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	for _, built := range []string{"0.1.0", release.Unreleased} {
		for _, command := range []string{"version", "--version"} {
			if code, _, errs := execute(t, built, command); code != 0 || errs != "" {
				t.Errorf("%s %s: code %d, stderr %q", built, command, code, errs)
			}
		}
	}
	if calls := transport.calls.Load(); calls != 0 {
		t.Errorf("version made %d network calls; it makes none", calls)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"restore-everything"}, {"version", "--nonsense"}, {"version", "--offline"}} {
		if code, _, _ := execute(t, "0.1.0", args...); code != exitUsage {
			t.Errorf("%v exits %d, want %d", args, code, exitUsage)
		}
	}
	if code, out, _ := execute(t, "0.1.0", "help"); code != 0 || !strings.Contains(out, "Usage\n") {
		t.Errorf("help: %d %q", code, out)
	}
}

// The earlier engine's app restore is gone: its commands are unknown, and the usage names none of them.
func TestTheEarlierEnginesRestoreCommandsAreGone(t *testing.T) {
	for _, command := range []string{"plan", "run", "drill", "resume", "abort", "switch-back"} {
		if code, _, errOut := execute(t, "0.1.0", command, "idp", "--cluster", "steel"); code != exitUsage || !strings.Contains(errOut, "unknown command") {
			t.Errorf("%s exits %d: %s", command, code, errOut)
		}
	}
	_, out, _ := execute(t, "0.1.0", "help")
	for _, gone := range []string{"\n  plan ", "\n  run ", "\n  drill ", "switch-back", "--resume", "--release", "beside|switch"} {
		if strings.Contains(out, gone) {
			t.Errorf("the usage still names %q", gone)
		}
	}
}

// The archive API server is the in-cluster command api of the one program and image: the usage names it, and it
// refuses to start without its log bucket.
func TestTheArchiveAPIServerIsTheCommandAPI(t *testing.T) {
	if !slices.Contains(serve.Commands, "api") {
		t.Fatalf("api is no in-cluster command: %v", serve.Commands)
	}
	if _, out, _ := execute(t, "0.1.0", "help", "in-cluster"); !strings.Contains(out, "\n  api ") {
		t.Errorf("the usage names no api: %q", out)
	}
	if code, _, errs := execute(t, "0.1.0", "api"); code != exitFailed || !strings.Contains(errs, "needs --bucket") {
		t.Errorf("api without flags: code %d, stderr %q", code, errs)
	}
}

// permissions prints every component's declared API requests by role, with the build's version first, which a
// deployment reads out of the release's image to check its roles against.
func TestPermissionsPrintsEveryRolesRulesWithTheVersion(t *testing.T) {
	code, out, errs := execute(t, "0.25.0", "permissions")
	if code != 0 || errs != "" {
		t.Fatalf("code %d, stderr %q", code, errs)
	}
	if !strings.HasPrefix(out, "version: 0.25.0\n") || !strings.Contains(out, "\nroles:\n") || !strings.Contains(out, "\n  yoink-coordinator:\n    cluster:\n") {
		t.Errorf("output %q", out)
	}
	if code, _, _ := execute(t, "0.25.0", "permissions", "extra"); code != exitUsage {
		t.Errorf("an argument: code %d", code)
	}
}

// crds prints the CRDs the build embeds, which the coordinator compares the cluster's with; the image's build runs it, so
// an image whose binary lacks them is never published.
func TestCRDsPrintsEveryEmbeddedCRD(t *testing.T) {
	code, out, errs := execute(t, "0.25.0", "crds")
	if code != 0 || errs != "" {
		t.Fatalf("code %d, stderr %q", code, errs)
	}
	if n := strings.Count(out, "kind: CustomResourceDefinition\n"); n < 19 {
		t.Errorf("%d CRDs", n)
	}
	if code, _, _ := execute(t, "0.25.0", "crds", "extra"); code != exitUsage {
		t.Errorf("an argument: code %d", code)
	}
}

// Every in-cluster command line gives check-deployment the flag set it parses, so a render's arguments are checked
// against exactly that set.
func TestCheckDeploymentKnowsEveryInClusterCommandsFlags(t *testing.T) {
	program := deployedProgram(context.Background())
	for _, command := range serve.Commands {
		if slices.Contains(serve.Flagless, command) {
			continue
		}
		lines := [][]string{{command}}
		if subs := serve.Subcommands[command]; subs != nil {
			lines = nil
			for _, sub := range subs {
				lines = append(lines, []string{command, sub})
			}
		}
		for _, line := range lines {
			if _, err := program.Flags(line); err != nil {
				t.Errorf("%v: %v", line, err)
			}
		}
	}
	for command, files := range serve.DeploymentFiles {
		fs, err := program.Flags([]string{command})
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		for name := range files {
			if fs.Lookup(name) == nil {
				t.Errorf("%s has no flag --%s", command, name)
			}
		}
	}
}

const checkedImage = "registry.example.com/yoink:v1@sha256:1111"

// copierRender is a copier Deployment with its arguments and the platform.json it mounts.
func copierRender(args, platform string) string {
	return `apiVersion: v1
kind: ConfigMap
metadata: {name: backup-platform}
data:
  platform.json: '` + platform + `'
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: backup-copier, namespace: backup}
spec:
  template:
    spec:
      containers:
        - name: copier
          image: ` + checkedImage + `
          args: [` + args + `]
          volumeMounts: [{name: platform, mountPath: /etc/yoink/platform.json, subPath: platform.json}]
      volumes: [{name: platform, configMap: {name: backup-platform}}]
` + placementRender()
}

// placementRender is the two-site placement (placementtest.Pair) as a chart renders it, which the copier's check of
// platform.json resolves.
func placementRender() string {
	var out strings.Builder
	for _, u := range placementtest.Objects(placementtest.Pair()) {
		doc, _ := yaml.Marshal(u.Object)
		out.WriteString("---\n")
		out.Write(doc)
	}
	return out.String()
}

const platform = `{"cluster":"c","captureSite":"region-a","defaultTier":"t2","objectsClass":"r60"}`

// check-deployment runs the build's own flag sets and its own check of platform.json on a render, from a file or
// standard input: a fitting render passes, an unknown flag and a platform.json the copier refuses fail.
func TestCheckDeploymentChecksARenderWithTheBuildsOwnChecks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "render.yaml")
	if err := os.WriteFile(file, []byte(copierRender("copier, --config=/etc/yoink/platform.json, --key-dir=/k", platform)), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := execute(t, "0.27.0", "check-deployment", "--image", checkedImage, file)
	if code != 0 || out != "ok Deployment backup/backup-copier container copier: copier\nok the render's declarations\n" {
		t.Errorf("a fitting render: code %d, stdout %q, stderr %q", code, out, errs)
	}
	// a procedure of external points whose list step the coordinator refuses fails the render
	declared := copierRender("copier, --config=/etc/yoink/platform.json, --key-dir=/k", platform) + `---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec: {procedureRef: {kind: ClusterBackupProcedure, name: snapshots}, source: {project: p-1}}
---
apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots}
spec:
  points: External
  actions: {list: [{exec: [cli, list, "$(copy.id)"], stdout: {file: /work/s.json}}]}
  externalPoints: {points: {from: s.json, id: id, resource: r, createdAt: c}}
`
	if err := os.WriteFile(file, []byte(declared), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := execute(t, "0.27.0", "check-deployment", "--image", checkedImage, file); code == 0 || !strings.Contains(errs, "ExternalPointPolicy snapshots: list step 1: a list step reads only $(source.<name>)") {
		t.Errorf("a refused list step: code %d, stderr %q", code, errs)
	}
	if err := os.WriteFile(file, []byte(copierRender("copier, --config=/etc/yoink/platform.json, --key-dir=/k", platform)), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ args, platform, want string }{
		"an unknown flag":    {"copier, --retired=1", platform, "flag provided but not defined: -retired"},
		"a refused platform": {"copier", `{"cluster":"c"}`, "the platform needs its cluster, capture site, default tier and objects class"},
	} {
		var stdout, stderr bytes.Buffer
		code := checkDeployment(context.Background(), []string{"--image", checkedImage}, strings.NewReader(copierRender(c.args, c.platform)), &stdout, &stderr)
		if code != exitFailed || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("%s: code %d, stderr %q", name, code, stderr.String())
		}
	}
	if code, _, _ := execute(t, "0.27.0", "check-deployment", file); code != exitUsage {
		t.Errorf("no --image: code %d", code)
	}
}

// Every command's flag set is made by internal/flagset, so that `flags` sees it.
func TestEveryFlagSetIsMadeByFlagset(t *testing.T) {
	direct := regexp.MustCompile(`(^|[^p])flag\.NewFlagSet\(`)
	err := filepath.WalkDir(moduleRoot, func(file string, entry fs.DirEntry, err error) error {
		// the program's own source only: no hidden directory, such as CI's module and build caches in .cache
		if err == nil && entry.IsDir() && file != moduleRoot && strings.HasPrefix(entry.Name(), ".") {
			return filepath.SkipDir
		}
		if err != nil || entry.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") ||
			filepath.Dir(file) == filepath.Join(moduleRoot, "internal", "flagset") {
			return err
		}
		source, err := os.ReadFile(file)
		if err == nil && direct.Match(source) {
			t.Errorf("%s calls flag.NewFlagSet; use flagset.New", file)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// buildCRDs is the build's CRDs as a render carries them, one document each, after edit has changed their objects.
func buildCRDs(t *testing.T, edit func(name string, crd map[string]any)) string {
	t.Helper()
	files, err := fs.Glob(deploy.CRDs, "*.yaml")
	if err != nil || len(files) == 0 {
		t.Fatalf("the build's CRDs: %v", err)
	}
	var out strings.Builder
	for _, f := range files {
		raw, err := fs.ReadFile(deploy.CRDs, f)
		if err != nil {
			t.Fatal(err)
		}
		var crd map[string]any
		if err := yaml.Unmarshal(raw, &crd); err != nil {
			t.Fatal(err)
		}
		edit(crd["metadata"].(map[string]any)["name"].(string), crd)
		doc, err := yaml.Marshal(crd)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString("---\n")
		out.Write(doc)
	}
	return out.String()
}

// check-deployment compares the schema of every CRD the render carries with the build's: a field the build writes or
// reads that the render's CRD lacks would be pruned by the API server without a word (a Restore's
// status.external.copy.exposedUntil, which the coordinator writes), so the render fails and names the CRD, version and path.
func TestCheckDeploymentRefusesACRDThatLacksAFieldOfTheBuild(t *testing.T) {
	file := filepath.Join(t.TempDir(), "render.yaml")
	write := func(crds string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(copierRender("copier, --config=/etc/yoink/platform.json, --key-dir=/k", platform)+crds), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(buildCRDs(t, func(string, map[string]any) {}))
	if code, out, errs := execute(t, "0.27.0", "check-deployment", "--image", checkedImage, file); code != 0 || !strings.Contains(out, "ok the schemas of the render's") {
		t.Errorf("the build's own CRDs: code %d, stdout %q, stderr %q", code, out, errs)
	}
	removed := false
	write(buildCRDs(t, func(name string, crd map[string]any) {
		if name != "restores.backup.yoink-backup.org" {
			return
		}
		for _, v := range crd["spec"].(map[string]any)["versions"].([]any) {
			props := v.(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
			for _, field := range []string{"status", "external", "copy"} {
				props = props["properties"].(map[string]any)[field].(map[string]any)
			}
			delete(props["properties"].(map[string]any), "exposedUntil")
			removed = true
		}
	}))
	if !removed {
		t.Fatal("the build's Restore has no status.external.copy.exposedUntil")
	}
	code, out, errs := execute(t, "0.27.0", "check-deployment", "--image", checkedImage, file)
	if code != exitFailed || !strings.Contains(errs, "restores.backup.yoink-backup.org v1alpha2 .status.external.copy.exposedUntil") {
		t.Errorf("a Restore CRD without status.external.copy.exposedUntil: code %d, stdout %q, stderr %q", code, out, errs)
	}
}
