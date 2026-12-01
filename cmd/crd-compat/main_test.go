package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// repository makes a Git repository in a temporary directory, enters it for the test's duration and returns a function
// that commits under a message and returns the commit's name.
func repository(t *testing.T) (gitIn func(args ...string) string, commit func(message string) string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	gitIn = func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitIn("init", "--quiet", "--initial-branch=main")
	n := 0
	commit = func(message string) string {
		t.Helper()
		n++
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(strings.Repeat("x", n)), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn("add", "file")
		gitIn("commit", "--quiet", "--no-gpg-sign", "-m", message)
		return gitIn("rev-parse", "HEAD")
	}
	return gitIn, commit
}

const zero = "0000000000000000000000000000000000000000"

// A pipeline's before-commit is the base when it names a commit of the repository.
func TestTheBaseIsTheNamedCommit(t *testing.T) {
	_, commit := repository(t)
	first := commit("first")
	commit("second")
	commit("third")
	got, err := resolveBase(first, "main")
	if err != nil || got != first {
		t.Fatalf("resolveBase(%s) = %q, %v; want %s", first, got, err, first)
	}
}

// A triggered, scheduled or web pipeline, and a branch's first push, have no before-commit (empty or all zeros): on
// the default branch the base is the commit's first parent.
func TestWithoutABeforeCommitTheDefaultBranchComparesWithItsFirstParent(t *testing.T) {
	_, commit := repository(t)
	commit("first")
	parent := commit("second")
	commit("third")
	for _, before := range []string{"", zero} {
		got, err := resolveBase(before, "main")
		if err != nil || got != parent {
			t.Errorf("resolveBase(%q) = %q, %v; want the first parent %s", before, got, err, parent)
		}
	}
}

// On another branch without a before-commit the base is where the branch left the default branch.
func TestWithoutABeforeCommitABranchComparesWithItsMergeBase(t *testing.T) {
	gitIn, commit := repository(t)
	commit("first")
	fork := commit("second")
	gitIn("checkout", "--quiet", "-b", "topic")
	commit("topic one")
	commit("topic two")
	gitIn("checkout", "--quiet", "main")
	commit("main moved on")
	gitIn("checkout", "--quiet", "topic")
	got, err := resolveBase(zero, "main")
	if err != nil || got != fork {
		t.Fatalf("resolveBase on topic = %q, %v; want the merge base %s", got, err, fork)
	}
}

// A clone may know the default branch only as a remote-tracking branch, as a CI clone does.
func TestTheDefaultBranchMayBeRemoteTracking(t *testing.T) {
	gitIn, commit := repository(t)
	commit("first")
	fork := commit("second")
	gitIn("update-ref", "refs/remotes/origin/main", fork)
	gitIn("checkout", "--quiet", "-b", "topic")
	gitIn("branch", "--quiet", "-D", "main")
	commit("topic one")
	got, err := resolveBase("", "main")
	if err != nil || got != fork {
		t.Fatalf("resolveBase = %q, %v; want the merge base %s with origin/main", got, err, fork)
	}
}

// A before-commit the clone lacks (a force push replaced it) and an unknown default branch fall back to the first parent.
func TestAnUnknownBeforeCommitFallsBackToTheFirstParent(t *testing.T) {
	_, commit := repository(t)
	commit("first")
	parent := commit("second")
	commit("third")
	got, err := resolveBase("1111111111111111111111111111111111111111", "")
	if err != nil || got != parent {
		t.Fatalf("resolveBase = %q, %v; want the first parent %s", got, err, parent)
	}
}

// The first commit of a repository has no base: there is nothing its CRDs must stay compatible with.
func TestTheFirstCommitHasNoBase(t *testing.T) {
	_, commit := repository(t)
	commit("first")
	got, err := resolveBase(zero, "main")
	if err != nil || got != "" {
		t.Fatalf("resolveBase = %q, %v; want no base", got, err)
	}
}
