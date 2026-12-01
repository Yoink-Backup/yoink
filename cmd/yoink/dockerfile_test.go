package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheImageBuildCopiesEveryFileTheBinaryCompiles: the Dockerfile's build stage copies only what it names, so a
// source file of the program's packages or a file one embeds that it leaves out builds a binary without it. Without
// the file that embedded the CRDs, the coordinator's CRD check got no files and panicked at start.
func TestTheImageBuildCopiesEveryFileTheBinaryCompiles(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(moduleRoot, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	var copied []string
	for _, line := range strings.Split(strings.Split(string(text), "FROM scratch")[0], "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "COPY" || strings.HasPrefix(fields[1], "--from") {
			continue
		}
		copied = append(copied, fields[1:len(fields)-1]...)
	}
	covered := func(path string) bool {
		for _, c := range copied {
			if ok, _ := filepath.Match(c, path); ok || path == c || strings.HasPrefix(path, strings.TrimSuffix(c, "/")+"/") {
				return true
			}
		}
		return false
	}
	root, err := filepath.Abs(moduleRoot)
	if err != nil {
		t.Fatal(err)
	}
	// every package of this module the binary compiles, with its source and embedded files
	list := exec.Command("go", "list", "-deps", "-json", ".")
	var out, stderr bytes.Buffer
	list.Stdout, list.Stderr = &out, &stderr
	if err := list.Run(); err != nil {
		t.Fatalf("go list: %v: %s", err, stderr.String())
	}
	packages := 0
	for decoder := json.NewDecoder(&out); ; {
		var pkg struct {
			Dir                 string
			Module              *struct{ Main bool }
			GoFiles, EmbedFiles []string
		}
		if err := decoder.Decode(&pkg); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if pkg.Module == nil || !pkg.Module.Main {
			continue
		}
		packages++
		dir, err := filepath.Rel(root, pkg.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for files, what := range map[*[]string]string{&pkg.GoFiles: "compiles", &pkg.EmbedFiles: "embeds"} {
			for _, file := range *files {
				if path := filepath.ToSlash(filepath.Join(dir, file)); !covered(path) {
					t.Errorf("the Dockerfile does not copy %s, which the binary %s", path, what)
				}
			}
		}
	}
	if packages < 10 {
		t.Fatalf("go list found only %d packages of the module", packages)
	}
}
