// Command crd-docs writes the resources' reference from the generated CRDs (internal/crddocs): one page per kind
// into the output directory and the index of the kinds beside it. go generate ./internal/api/v1alpha2 runs it after
// controller-gen, and a test there fails when the committed pages are not what it writes.
//
//	go run ./cmd/crd-docs --crds deploy/charts/yoink/files/crds --output docs/resources --index docs/resources.md
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Yoink-Backup/yoink/internal/crddocs"
)

func main() {
	crds := flag.String("crds", "", "the directory of the generated CRDs")
	output := flag.String("output", "", "the directory of the kinds' pages; pages of kinds that are gone are removed")
	index := flag.String("index", "", "the file of the kinds' index")
	flag.Parse()
	if err := run(*crds, *output, *index); err != nil {
		fmt.Fprintln(os.Stderr, "crd-docs:", err)
		os.Exit(1)
	}
}

func run(crds, output, index string) error {
	files, err := filepath.Glob(filepath.Join(crds, "*.yaml"))
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("%s holds no CRD", crds)
	}
	var kinds []crddocs.Kind
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		parsed, err := crddocs.Parse(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		kinds = append(kinds, parsed...)
	}
	old, err := filepath.Glob(filepath.Join(output, "*.md"))
	if err != nil {
		return err
	}
	for _, page := range old {
		if err := os.Remove(page); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(output, 0o755); err != nil {
		return err
	}
	for _, kind := range kinds {
		if err := os.WriteFile(filepath.Join(output, kind.File()), []byte(kind.Page()), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(index, []byte(crddocs.Index(kinds)), 0o644)
}
