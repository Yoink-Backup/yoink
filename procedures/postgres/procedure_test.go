// Package postgres_test runs the procedure postgres-logical (values.yaml) in the images its runtime declares, composed as
// a step's Job composes them: the upstream PostgreSQL image, the upstream Python image's directory copied out by the
// program's copy-tool and mounted read-only, the scripts mounted read-only and the runtime's PATH. postgres17_smoke.py
// then exercises capture, restore, verify and into against a real server, and the image as the recovery service's server.
//
// It needs a container engine with a docker-compatible CLI and pulls the images from their registries, so it runs only
// with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another CLI, such as podman.
package postgres_test

import (
	"bytes"
	"cmp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type image struct {
	Digest  string `json:"digest"`
	Sources []struct {
		Registry string `json:"registry"`
	} `json:"sources"`
}

func (i image) ref() string {
	for _, s := range i.Sources {
		if s.Registry != "" {
			return s.Registry + "@" + i.Digest
		}
	}
	return ""
}

type runtimeSpec struct {
	Image image `json:"image"`
	Tools []struct {
		Name      string `json:"name"`
		Image     image  `json:"image"`
		From      string `json:"from"`
		MountPath string `json:"mountPath"`
	} `json:"tools"`
	Files struct {
		MountPath string            `json:"mountPath"`
		Items     map[string]string `json:"items"`
	} `json:"files"`
	Path []string `json:"path"`
}

// clientRuntime is the runtime postgres-client as values.yaml declares it.
func clientRuntime(t *testing.T) runtimeSpec {
	t.Helper()
	raw, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		ProcedureCatalog struct {
			SharedRuntimes map[string]runtimeSpec `json:"sharedRuntimes"`
		} `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	rt, ok := values.ProcedureCatalog.SharedRuntimes["postgres-client"]
	if !ok || rt.Image.ref() == "" || len(rt.Tools) != 1 || rt.Tools[0].Image.ref() == "" || len(rt.Path) == 0 {
		t.Fatalf("values.yaml declares no complete runtime postgres-client: %+v", rt)
	}
	return rt
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(cmp.Or(os.Getenv("DOCKER"), "docker"), args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("docker %s: %v\n%s\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// platform is what the copied tool runs on: the image's C library and its distribution release.
func platform(t *testing.T, ref string) string {
	t.Helper()
	release := docker(t, "run", "--rm", "--entrypoint", "sh", ref, "-c", ". /etc/os-release && echo $ID $VERSION_CODENAME")
	return release + ", " + docker(t, "run", "--rm", "--entrypoint", "getconf", ref, "GNU_LIBC_VERSION")
}

func TestTheProcedureRunsInTheUpstreamImages(t *testing.T) {
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to run the procedure in its images")
	}
	rt := clientRuntime(t)
	server, tool := rt.Image.ref(), rt.Tools[0]
	for _, ref := range []string{server, tool.Image.ref()} {
		docker(t, "pull", "--quiet", ref)
	}
	// the copy runs on the server image's libraries: a tool from another libc or release may fail at any call
	if s, p := platform(t, server), platform(t, tool.Image.ref()); s != p {
		t.Fatalf("the tool %s is built for %s, the runtime's image for %s: pin images of the same release", tool.Name, p, s)
	}

	dir := t.TempDir()
	program := filepath.Join(dir, "yoink")
	build := exec.Command("go", "build", "-buildvcs=false", "-o", program, "github.com/Yoink-Backup/yoink")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the program: %v\n%s", err, out)
	}
	// the tool's init container: the program copies the directory as the step's user into an empty directory
	copied := filepath.Join(dir, "tool")
	if err := os.Mkdir(copied, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(copied, 0o777); err != nil {
		t.Fatal(err)
	}
	// the copy belongs to the step's user, whose files only a container removes
	t.Cleanup(func() {
		docker(t, "run", "--rm", "--network", "none", "-v", copied+":/tool", "--entrypoint", "find", server, "/tool", "-mindepth", "1", "-delete")
	})
	docker(t, "run", "--rm", "--read-only", "--user", "65532:65532", "--network", "none",
		"-v", program+":/tools/yoink:ro", "-v", copied+":/run/yoink/tool",
		"--entrypoint", "/tools/yoink", tool.Image.ref(), "copy-tool", tool.From, "/run/yoink/tool")
	files := filepath.Join(dir, "files")
	if err := os.Mkdir(files, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range rt.Files.Items {
		if err := os.WriteFile(filepath.Join(files, name), []byte(content), 0o555); err != nil {
			t.Fatal(err)
		}
	}
	smoke, err := filepath.Abs("postgres17_smoke.py")
	if err != nil {
		t.Fatal(err)
	}
	// the step's container: a read-only image with the tool and the files mounted read-only, the runtime's PATH, and
	// the smoke test's source server and recovery service on private scratch
	docker(t, "run", "--rm", "--read-only", "--network", "none",
		"--tmpfs", "/work", "--tmpfs", "/tmp", "--tmpfs", "/var/run/postgresql",
		"-v", copied+":"+tool.MountPath+":ro", "-v", files+":"+rt.Files.MountPath+":ro", "-v", smoke+":/smoke/postgres17_smoke.py:ro",
		"-e", "PATH="+strings.Join(rt.Path, ":"), "--entrypoint", tool.MountPath+"/bin/python3",
		server, "-I", "/smoke/postgres17_smoke.py")
}
