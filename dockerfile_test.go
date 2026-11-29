package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestTheImageBuildCopiesEveryFileTheBinaryCompiles: the Dockerfile's build stage copies only what it names, so a
// source file of package main or a file it embeds that it leaves out builds a binary without it. Without crds.go and
// the CRDs it embeds, the coordinator's CRD check got no files and panicked at start.
func TestTheImageBuildCopiesEveryFileTheBinaryCompiles(t *testing.T) {
	text, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	var copied []string
	for _, line := range strings.Split(string(text), "\n") {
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
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	embed := regexp.MustCompile(`(?m)^//go:embed (.+)$`)
	for _, source := range sources {
		if strings.HasSuffix(source, "_test.go") {
			continue
		}
		if !covered(source) {
			t.Errorf("the Dockerfile does not copy %s, which the binary compiles", source)
		}
		body, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range embed.FindAllStringSubmatch(string(body), -1) {
			for _, pattern := range strings.Fields(m[1]) {
				files, err := filepath.Glob(pattern)
				if err != nil || len(files) == 0 {
					t.Fatalf("%s embeds %s, which matches no file", source, pattern)
				}
				for _, f := range files {
					if !covered(f) {
						t.Errorf("the Dockerfile does not copy %s, which %s embeds", f, source)
					}
				}
			}
		}
	}
}
