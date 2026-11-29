// Command crd-compat fails when the generated CRDs (deploy/charts/yoink/files/crds) changed since a base commit in a way
// objects of the base's schema may no longer fit (internal/crdcompat), unless the change is a new version or the allow
// file internal/api/v1alpha2/compat.allow names its migration. The pipeline runs it against the change's base:
//
//	go run ./cmd/crd-compat --base <commit>
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/crdcompat"
)

const (
	crds  = "deploy/charts/yoink/files/crds"
	allow = "internal/api/v1alpha2/compat.allow"
)

func main() {
	base := flag.String("base", "", "the commit whose CRDs the working tree's must stay compatible with")
	flag.Parse()
	if err := run(*base); err != nil {
		fmt.Fprintln(os.Stderr, "crd-compat:", err)
		os.Exit(1)
	}
}

func git(args ...string) ([]byte, error) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func run(base string) error {
	if base == "" {
		return fmt.Errorf("--base names the commit to compare with")
	}
	listed, err := git("ls-tree", "--name-only", base, crds+"/")
	if err != nil {
		return err
	}
	old, current := map[string][]byte{}, map[string][]byte{}
	for _, file := range strings.Fields(string(listed)) {
		if path.Ext(file) != ".yaml" {
			continue
		}
		if old[file], err = git("show", base+":"+file); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(crds)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if path.Ext(e.Name()) == ".yaml" {
			if current[e.Name()], err = os.ReadFile(path.Join(crds, e.Name())); err != nil {
				return err
			}
		}
	}
	text, err := os.ReadFile(allow)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	allowed, err := crdcompat.ParseAllowed(string(text))
	if err != nil {
		return fmt.Errorf("%s: %w", allow, err)
	}
	found, err := crdcompat.Breaking(old, current, allowed)
	if err != nil {
		return err
	}
	for _, f := range found {
		fmt.Println("BREAKING", f)
	}
	if len(found) > 0 {
		return fmt.Errorf("%d changes objects of %s's schema may no longer fit: change the field in a new version, or migrate the live objects and name the change in %s", len(found), base, allow)
	}
	fmt.Println("the CRDs take every object of", base+"'s")
	return nil
}
