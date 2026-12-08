package e2e_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// Argo CD notices a commit only when it next resolves its branch, and without a webhook that takes up to its
// reconciliation timeout plus jitter, and once more the timeout when the refresh before read the branch from the
// repository server's cache of the remote's references, which lives as long as the reconciliation timeout. The rig's
// waits for a commit Argo CD applies outlast that, twice over. (main's pipeline once failed the discard of the role:
// with Argo CD's defaults, three minutes and one, the commit after the database's went unseen for five minutes.)
func TestTheRigsCommitWaitsOutlastArgoCDsNoticeOfACommit(t *testing.T) {
	notice := 2*argoCDReconciliation + argoCDJitter
	raw, err := os.ReadFile(filepath.Join("testdata", "fresh", "plan.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Spec struct {
			Phases map[string]struct {
				Steps []struct {
					Name      string         `json:"name"`
					ActionRef string         `json:"actionRef"`
					With      map[string]any `json:"with"`
				} `json:"steps"`
			} `json:"phases"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}
	waits := 0
	for phase, p := range plan.Spec.Phases {
		for _, s := range p.Steps {
			if s.ActionRef != "git-commit-and-wait" || s.With["waitResource"] != "argoproj.io/applications" {
				continue
			}
			waits++
			timeout, err := time.ParseDuration(fmt.Sprint(s.With["timeout"]))
			if err != nil {
				t.Fatalf("%s.%s: %v", phase, s.Name, err)
			}
			if timeout < 2*notice {
				t.Errorf("%s.%s waits %s for a commit, which Argo CD may notice only after %s", phase, s.Name, timeout, notice)
			}
		}
	}
	if waits == 0 {
		t.Fatal("the plan waits for no commit Argo CD applies")
	}
}
