package deploycheck

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"os"
	"slices"
	"strings"
	"testing"
)

const image = "registry.example.com/yoink:v1@sha256:1111"

// program is a build with two commands: copier, whose --config names a JSON file with a cluster, and worker, whose
// subcommands share one set.
func program() Program {
	return Program{
		Commands:    []string{"copier", "worker", "install"},
		Subcommands: map[string][]string{"worker": {"backup", "test"}},
		Flagless:    []string{"install"},
		Flags: func(line []string) (*flag.FlagSet, error) {
			fs := flag.NewFlagSet(line[0], flag.ContinueOnError)
			switch line[0] {
			case "copier":
				fs.String("config", "/etc/yoink/platform.json", "")
				fs.Duration("every", 0, "")
			case "worker":
				fs.String("data-set", "", "")
			default:
				return nil, errors.New("no such command")
			}
			return fs, nil
		},
		Files: map[string]map[string]func(string, string) error{
			"copier": {"config": func(path, render string) error {
				if whole, err := os.ReadFile(render); err != nil || !strings.Contains(string(whole), "kind: Deployment") {
					return fmt.Errorf("the whole render is not given: %v", err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				var p struct {
					Cluster string `json:"cluster"`
				}
				if err := json.Unmarshal(raw, &p); err != nil {
					return err
				}
				if p.Cluster == "" {
					return errors.New("the platform needs a cluster")
				}
				return nil
			}},
		},
	}
}

// render is a Deployment of the copier with args, which mounts platform.json from a ConfigMap, plus extra documents.
func render(args string, platform string, extra ...string) string {
	docs := []string{`apiVersion: v1
kind: ConfigMap
metadata: {name: backup-platform}
data:
  platform.json: '` + platform + `'`, `apiVersion: apps/v1
kind: Deployment
metadata: {name: backup-copier, namespace: backup}
spec:
  template:
    spec:
      containers:
        - name: copier
          image: ` + image + `
          args: [` + args + `]
          env: [{name: EVERY, value: 5m}]
          volumeMounts:
            - {name: platform, mountPath: /etc/yoink/platform.json, subPath: platform.json, readOnly: true}
        - name: other
          image: registry.example.com/other:v2
          args: [--whatever]
      volumes:
        - {name: platform, configMap: {name: backup-platform}}`}
	return strings.Join(append(docs, extra...), "\n---\n")
}

func check(t *testing.T, manifests string) ([]string, error) {
	t.Helper()
	return Check(strings.NewReader(manifests), image, program())
}

// A deployment whose every container of the image runs a command of the build, with flags it takes, and gives every
// file a command reads one the command accepts, passes; containers of other images are not this build's.
func TestAFittingDeploymentPasses(t *testing.T) {
	cron := `apiVersion: batch/v1
kind: CronJob
metadata: {name: backup-test, namespace: backup}
spec:
  jobTemplate:
    spec:
      template:
        spec:
          initContainers:
            - {name: install, image: ` + image + `, args: [install, /yoink/bin]}
          containers:
            - {name: worker, image: ` + image + `, command: [/yoink], args: [worker, test, --data-set=db]}`
	lines, err := check(t, render(`copier, --config=/etc/yoink/platform.json, "--every=$(EVERY)"`, `{"cluster":"a"}`, cron, "", "null"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"ok Deployment backup/backup-copier container copier: copier",
		"ok CronJob backup/backup-test container install: install", "ok CronJob backup/backup-test container worker: worker test"}
	if !slices.Equal(lines, want) {
		t.Errorf("lines %q, want %q", lines, want)
	}
}

// The default of a file's flag is the file the command reads, so the deployment must give it there.
func TestTheDefaultPathOfAFileFlagIsChecked(t *testing.T) {
	if _, err := check(t, render("copier", `{"cluster":"a"}`)); err != nil {
		t.Errorf("the mounted default: %v", err)
	}
	_, err := check(t, render("copier, --config=/elsewhere.json", `{"cluster":"a"}`))
	if err == nil || !strings.Contains(err.Error(), "/elsewhere.json") {
		t.Errorf("an unmounted file: %v", err)
	}
}

// Everything that does not fit the build fails, each with the container and what does not fit.
func TestWhatDoesNotFitFails(t *testing.T) {
	for name, c := range map[string]struct{ manifests, want string }{
		"an unknown command":    {render("lock-steal", `{"cluster":"a"}`), `unknown command "lock-steal"`},
		"no command":            {render("", `{"cluster":"a"}`), "names no command"},
		"an unknown flag":       {render("copier, --retired=1", `{"cluster":"a"}`), "flag provided but not defined: -retired"},
		"a value of wrong type": {render("copier, --every=soon", `{"cluster":"a"}`), `invalid value "soon" for flag -every`},
		"an argument":           {render("copier, extra", `{"cluster":"a"}`), `takes no arguments: [extra]`},
		"an unknown subcommand": {render("worker, seal", `{"cluster":"a"}`), `unknown subcommand "worker seal"`},
		"another entrypoint":    {strings.Replace(render("copier", `{"cluster":"a"}`), "args: [copier]", "command: [sh, -c]\n          args: [copier]", 1), "runs [sh -c], not the program"},
		"a file it refuses":     {render("copier", `{"region":"a"}`), "copier --config /etc/yoink/platform.json: the platform needs a cluster"},
		"a missing ConfigMap":   {strings.Replace(render("copier", `{"cluster":"a"}`), "name: backup-platform}\n", "name: renamed}\n", 1), "ConfigMap backup-platform is not in the render"},
		"no container at all":   {"apiVersion: v1\nkind: ConfigMap\nmetadata: {name: x}", "no container runs " + image},
	} {
		_, err := check(t, c.manifests)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if err != nil && c.want != "no container runs "+image && !strings.Contains(err.Error(), "backup/backup-copier container") {
			t.Errorf("%s: %v names no container", name, err)
		}
	}
}

// A file can come from a directory mount, an item's path, a projected volume or a Secret of the render.
func TestFilesFromEveryKindOfMount(t *testing.T) {
	directory := strings.Replace(render("copier, --config=/etc/yoink/conf/p.json", `{"cluster":"a"}`),
		"{name: platform, mountPath: /etc/yoink/platform.json, subPath: platform.json, readOnly: true}",
		"{name: platform, mountPath: /etc/yoink/conf}", 1)
	directory = strings.Replace(directory, "configMap: {name: backup-platform}",
		"configMap: {name: backup-platform, items: [{key: platform.json, path: p.json}]}", 1)
	projected := strings.Replace(render("copier", `{"cluster":"a"}`), "configMap: {name: backup-platform}",
		"projected: {sources: [{configMap: {name: backup-platform}}]}", 1)
	secret := strings.Replace(strings.Replace(render("copier", `{"cluster":"a"}`), "configMap: {name: backup-platform}",
		"secret: {secretName: backup-platform}", 1), "kind: ConfigMap\nmetadata: {name: backup-platform}\ndata:\n  platform.json: '{\"cluster\":\"a\"}'",
		"kind: Secret\nmetadata: {name: backup-platform}\ndata:\n  platform.json: eyJjbHVzdGVyIjoiYSJ9", 1)
	for name, manifests := range map[string]string{"directory": directory, "projected": projected, "secret": secret} {
		if _, err := check(t, manifests); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A Secret's stringData overrides its data, as the API server keeps it, every time.
func TestASecretsStringDataOverridesItsData(t *testing.T) {
	secret := strings.Replace(strings.Replace(render("copier", `{"cluster":"a"}`), "configMap: {name: backup-platform}",
		"secret: {secretName: backup-platform}", 1), "kind: ConfigMap\nmetadata: {name: backup-platform}\ndata:\n  platform.json: '{\"cluster\":\"a\"}'",
		"kind: Secret\nmetadata: {name: backup-platform}\ndata:\n  platform.json: e30=\nstringData:\n  platform.json: '{\"cluster\":\"a\"}'", 1)
	for range 20 {
		if _, err := check(t, secret); err != nil {
			t.Fatalf("stringData lost to data: %v", err)
		}
	}
}

// A command line whose flags parse is still run through the build's own checks of its arguments (Validate): a flag the
// build requires and the render omits fails the check, and the line the build takes passes.
func TestACommandLineTheBuildRefusesAtStartFails(t *testing.T) {
	p := program()
	var validated [][]string
	p.Validate = func(line []string) error {
		validated = append(validated, line)
		if !slices.Contains(line, "--every=5m") {
			return errors.New("copier requires --every")
		}
		return nil
	}
	if _, err := Check(strings.NewReader(render(`copier, --config=/etc/yoink/platform.json`, `{"cluster":"a"}`)), image, p); err == nil ||
		!strings.Contains(err.Error(), "requires --every") {
		t.Fatalf("a line the build refuses passed: %v", err)
	}
	if _, err := Check(strings.NewReader(render(`copier, --config=/etc/yoink/platform.json, "--every=$(EVERY)"`, `{"cluster":"a"}`)), image, p); err != nil {
		t.Fatal(err)
	}
	if want := []string{"copier", "--config=/etc/yoink/platform.json", "--every=5m"}; !slices.Equal(validated[len(validated)-1], want) {
		t.Fatalf("validated %q, want the expanded line %q", validated[len(validated)-1], want)
	}
}

// The build checks what a render declares for it beside its containers, such as its procedures and policies: what the
// build would refuse when it reads them fails the render, and each object the check passes is a line.
func TestTheBuildsDeclarationsCheckRunsOnTheRender(t *testing.T) {
	declared := `apiVersion: backup.yoink-backup.org/v1alpha2
kind: ExternalPointPolicy
metadata: {name: snapshots}
spec: {procedureRef: {kind: ClusterBackupProcedure, name: snapshots}}`
	p := program()
	var seen []string
	p.Declarations = func(objects []map[string]any) error {
		for _, o := range objects {
			seen = append(seen, o["kind"].(string))
		}
		return errors.New("ExternalPointPolicy snapshots: list step 2: a list step reads only $(source.<name>)")
	}
	_, err := Check(strings.NewReader(render(`copier, --config=/etc/yoink/platform.json`, `{"cluster":"a"}`, declared, "", "null")), image, p)
	if err == nil || !strings.Contains(err.Error(), "the render's declarations: ExternalPointPolicy snapshots: list step 2") || !slices.Contains(seen, "ExternalPointPolicy") {
		t.Fatalf("the declarations' check: %v (%v)", err, seen)
	}
}

// A procedure's content-digest annotation must be the digest this build computes from the render, with the platform
// image its change tests' steps run with: a container's --change-test-platform-image, else the checked image itself.
func TestAProceduresContentDigestAnnotationIsChecked(t *testing.T) {
	pinned := "registry.example.com/yoink:v1@sha256:" + strings.Repeat("1", 64)
	other := "registry.example.com/yoink:v0@sha256:" + strings.Repeat("2", 64)
	runtime := `apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupRuntime
metadata: {name: tools}
spec:
  image: {digest: "sha256:` + strings.Repeat("a", 64) + `", platform: linux/amd64, sources: [{recoveryBundle: true}]}`
	spec := map[string]any{"points": "External", "actions": map[string]any{"restore": []any{map[string]any{"name": "copy", "exec": []any{"copy"},
		"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "tools"}}}}}
	digest := func(image string) string {
		d, err := contentdigest.Of(contentdigest.Object{Kind: "ClusterBackupProcedure", Name: "snapshots", Spec: spec},
			[]contentdigest.Object{{Kind: "ClusterBackupRuntime", Name: "tools", Spec: map[string]any{"image": map[string]any{"digest": "sha256:" + strings.Repeat("a", 64), "platform": "linux/amd64"}}}}, image)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	procedure := func(annotation string) string {
		raw, _ := json.Marshal(spec)
		return `apiVersion: backup.yoink-backup.org/v1alpha2
kind: ClusterBackupProcedure
metadata: {name: snapshots, annotations: {yoink-backup.org/content-digest: "` + annotation + `"}}
spec: ` + string(raw)
	}
	manifests := func(args, annotation string) string {
		return strings.ReplaceAll(render(args, `{"cluster":"a"}`, runtime, procedure(annotation)), image, pinned)
	}
	run := func(m string) error {
		_, err := Check(strings.NewReader(m), pinned, program())
		return err
	}
	if err := run(manifests("copier", digest(pinned))); err != nil {
		t.Fatalf("the build's own digest: %v", err)
	}
	if err := run(manifests("copier", digest(other))); err == nil || !strings.Contains(err.Error(), "ClusterBackupProcedure snapshots") {
		t.Fatalf("a digest of another image: %v", err)
	}
	withFlag := `copier, "--change-test-platform-image=` + other + `"`
	program := program()
	program.Flags = func(line []string) (*flag.FlagSet, error) {
		fs := flag.NewFlagSet(line[0], flag.ContinueOnError)
		fs.String("config", "/etc/yoink/platform.json", "")
		fs.String("change-test-platform-image", "", "")
		return fs, nil
	}
	if _, err := Check(strings.NewReader(manifests(withFlag, digest(other))), pinned, program); err != nil {
		t.Fatalf("the change-test image's digest: %v", err)
	}
	if _, err := Check(strings.NewReader(manifests(withFlag, digest(pinned))), pinned, program); err == nil {
		t.Fatal("the build's own image when the deployment names a change-test image")
	}
}
