// Command crd-compat fails when the generated CRDs (deploy/charts/yoink/files/crds) changed since a base commit in a way
// objects of the base's schema may no longer fit (internal/crdcompat), unless the change is a new version or the allow
// file internal/api/v1alpha2/compat.allow names its migration. The pipeline runs it against the change's base:
//
//	go run ./cmd/crd-compat --base <commit> --default-branch <branch>
//
// A pipeline without a before-commit (triggered, scheduled or started by hand, or a branch's first push) names none,
// or the all-zero object name, and a force push may name one the clone lacks. The base is then where the commit left
// the default branch (the merge base with it, local or origin's), or on the default branch itself the commit's first
// parent; the first commit of a repository has no base and so nothing to stay compatible with.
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
	base := flag.String("base", "", "the commit whose CRDs the working tree's must stay compatible with; empty or all zeros: see the package doc")
	branch := flag.String("default-branch", "", "the default branch, whose merge base is the base when --base names no commit")
	flag.Parse()
	resolved, err := resolveBase(*base, *branch)
	if err == nil {
		if resolved == "" {
			fmt.Println("no base commit: the first commit's CRDs have nothing to stay compatible with")
			return
		}
		if resolved != *base {
			fmt.Printf("--base %q names no commit of the clone: comparing with %s\n", *base, resolved)
		}
		err = run(resolved)
	}
	if err != nil {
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

// commitName returns the full name of the commit rev names, or "" when the clone has no such commit.
func commitName(rev string) string {
	out, err := git("rev-parse", "--verify", "--quiet", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// resolveBase returns the commit to compare with: base when it names a commit of the clone; otherwise the merge base of
// HEAD with the default branch (local, else origin's) when that is not HEAD itself, else HEAD's first parent, and ""
// for a commit without a parent.
func resolveBase(base, defaultBranch string) (string, error) {
	if base != "" && strings.Trim(base, "0") != "" {
		if name := commitName(base); name != "" {
			return name, nil
		}
	}
	head := commitName("HEAD")
	if head == "" {
		return "", fmt.Errorf("HEAD names no commit")
	}
	if defaultBranch != "" {
		for _, ref := range []string{"refs/heads/" + defaultBranch, "refs/remotes/origin/" + defaultBranch} {
			if commitName(ref) == "" {
				continue
			}
			out, err := git("merge-base", "HEAD", ref)
			if err != nil {
				continue
			}
			if fork := strings.TrimSpace(string(out)); fork != head {
				return fork, nil
			}
			break
		}
	}
	return commitName("HEAD^1"), nil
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
