// Package opentofustates_test runs the restore of the procedure opentofu-states (the chart's recipe opentofu-states) in the images its runtimes
// declare: tofu_states.py makes the load and verify scripts from a point's archive in the upstream Python image, and the
// upstream PostgreSQL image's psql loads the states into an empty server and checks them, as the procedure's restore and
// verify steps do. It runs only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another
// docker-compatible CLI, such as podman.
package opentofustates_test

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/internal/replay"
)

type image struct {
	Digest  string `json:"digest"`
	Sources []struct {
		Registry string `json:"registry"`
	} `json:"sources"`
}

func (i image) ref() string { return i.Sources[0].Registry + "@" + i.Digest }

func runtimeImage(t *testing.T, file, name string) image {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		ProcedureCatalog struct {
			SharedRuntimes map[string]struct {
				Image image `json:"image"`
			} `json:"sharedRuntimes"`
		} `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	return values.ProcedureCatalog.SharedRuntimes[name].Image
}

func docker(t *testing.T, stdin []byte, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(cmp.Or(os.Getenv("DOCKER"), "docker"), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), &exec.ExitError{ProcessState: cmd.ProcessState, Stderr: stderr.Bytes()}
	}
	return stdout.String(), nil
}

func must(t *testing.T, stdin []byte, args ...string) string {
	t.Helper()
	out, err := docker(t, stdin, args...)
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, err.(*exec.ExitError).Stderr)
	}
	return out
}

// archive is a point's states archive as tofu_states.py capture writes it.
func archive(t *testing.T, states map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	type entry struct {
		Name   string `json:"name"`
		Serial int    `json:"serial"`
		Size   int    `json:"size"`
		SHA256 string `json:"sha256"`
	}
	var entries []entry
	add := func(name string, data []byte) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"network", "prod/cluster"} {
		sum := sha256.Sum256([]byte(states[name]))
		entries = append(entries, entry{name, 3, len(states[name]), hex.EncodeToString(sum[:])})
		add("states/"+strings.ReplaceAll(name, "/", "%2F")+".tfstate", []byte(states[name]))
	}
	index, err := json.Marshal(map[string]any{"project": "group/project", "states": entries})
	if err != nil {
		t.Fatal(err)
	}
	add("index.json", index)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestAPointsStatesRestoreIntoTheUpstreamImages(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the procedure in its images")
	}
	python := runtimeImage(t, recipe.Path("opentofu-states"), "opentofu-states").ref()
	postgres := runtimeImage(t, recipe.Path("postgres"), "postgres-17").ref()
	script, err := filepath.Abs("tofu_states.py")
	if err != nil {
		t.Fatal(err)
	}
	point := archive(t, map[string]string{
		"network":      `{"version":4,"serial":3,"lineage":"n","outputs":{"name":{"value":"it's"}}}`,
		"prod/cluster": `{"version":4,"serial":3,"lineage":"p"}`,
	})
	// the steps and the recovery service's server as the coordinator runs them: the platform's security context
	p := containertest.New(t)
	scripts := map[string]string{}
	for _, args := range [][]string{{"load-sql", "--scratch", "/work"}, {"verify-sql"}} {
		out, err := p.Run(replay.Container{Image: python, Network: "none", Entrypoint: "python3", Args: append([]string{"/procedure/tofu_states.py"}, args...), Tmpfs: []string{"/work"},
			Mounts: []replay.Mount{{Source: script, Target: "/procedure/tofu_states.py", ReadOnly: true}}}, point)
		if err != nil {
			t.Fatal(err)
		}
		scripts[args[0]] = out
	}
	name := p.Start(replay.Container{Image: postgres, Network: "none", Tmpfs: []string{"/var/lib/postgresql/data", "/var/run/postgresql", "/tmp"},
		Secrets: map[string]string{"POSTGRES_PASSWORD": "test", "PGDATA": "/var/lib/postgresql/data/pgdata"}})
	p.Ready(name, []string{"pg_isready", "-q", "-h", "127.0.0.1", "-U", "postgres"}, 2*time.Minute)
	psql := []string{"exec", "-i", "-e", "PGPASSWORD=test", name, "psql", "-h", "127.0.0.1", "-U", "postgres", "--no-password", "--quiet", "--set=ON_ERROR_STOP=1", "--file=-"}
	must(t, []byte(scripts["load-sql"]), psql...)
	must(t, []byte(scripts["verify-sql"]), psql...)
	// a state that differs from the point fails the check
	must(t, []byte("UPDATE terraform_remote_state.states SET data = data || ' ' WHERE name = 'network';\n"), psql...)
	if _, err := docker(t, []byte(scripts["verify-sql"]), psql...); err == nil {
		t.Fatal("the check passed a state that differs from the point")
	}
}
