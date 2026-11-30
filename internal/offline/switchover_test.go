package offline_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
)

// switchover plan prints the review document and exits 0; a plan that cannot run exits 1 after naming each problem.
func TestSwitchoverPlanPrintsTheReviewAndFailsOnAProblem(t *testing.T) {
	plan, actions := "../switchover/testdata/fresh/plan.yaml", "../switchover/testdata/actions.yaml"
	var out, errOut bytes.Buffer
	env := &offline.Env{In: strings.NewReader(""), Out: &out, Err: &errOut}
	if code := offline.Main(context.Background(), []string{"switchover", "plan", "--plan", plan, "--plan", actions}, env); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "SwitchoverPlan cluster-a-to-cluster-b-drill (fresh)") || !strings.Contains(out.String(), "problems:\n  none") {
		t.Fatalf("report:\n%s", out.String())
	}
	raw, err := os.ReadFile(plan)
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(broken, bytes.Replace(raw, []byte("actionRef: smoke-http"), []byte("actionRef: absent"), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := offline.Main(context.Background(), []string{"switchover", "plan", "--plan", broken, "--plan", actions, "--json"}, env); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), "verify.shop-answers: the files declare no SwitchoverAction absent") {
		t.Fatalf("report:\n%s", out.String())
	}
	if code := offline.Main(context.Background(), []string{"switchover", "unknown"}, env); code != 2 {
		t.Fatalf("an unknown command: exit %d", code)
	}
}
