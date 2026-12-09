package offline

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/deploy"
)

// Ctrl-C or SIGTERM at a confirmation prompt ends the prompt with the context's error, which interrupts the run
// there, instead of leaving it waiting for a line that never comes.
func TestASignalEndsAConfirmationPrompt(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	term := &terminal{in: bufio.NewReader(r), out: &out, who: "a person"}
	done := make(chan error, 1)
	go func() {
		_, err := term.Confirm(ctx, "restore.release", "Run it?", nil, "sw-1")
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the prompt ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the prompt still waits after the signal")
	}
}

// switchover plan --bind checks the cluster of a plan's API binding: a target whose Yoink!'s Restore lacks a field
// this program writes is a problem naming both releases; a target without Yoink! yet is none.
func TestThePlanChecksTheTargetsReleaseWhenItsBindingIsGiven(t *testing.T) {
	serve := func(change func(name string, crd map[string]any)) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			name := path.Base(r.URL.Path)
			plural, group, _ := strings.Cut(name, ".")
			raw, err := fs.ReadFile(deploy.CRDs, group+"_"+plural+".yaml")
			if err != nil || change == nil {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
				return
			}
			var crd map[string]any
			if err := yaml.Unmarshal(raw, &crd); err != nil {
				t.Error(err)
			}
			change(name, crd)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(crd)
		}))
		t.Cleanup(srv.Close)
		dir := t.TempDir()
		for k, v := range map[string]string{"server": srv.URL, "token": "t"} {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	older := serve(func(name string, crd map[string]any) {
		crd["metadata"].(map[string]any)["annotations"].(map[string]any)["backup.yoink-backup.org/version"] = "0.24.0"
		if name == "restores.backup.yoink-backup.org" {
			spec := crd["spec"].(map[string]any)["versions"].([]any)[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)["properties"].(map[string]any)["spec"].(map[string]any)
			delete(spec["properties"].(map[string]any), "import")
		}
	})
	plan := []string{"switchover", "plan", "--point", "none", "--plan", "../switchover/testdata/fresh/plan.yaml", "--plan", "../switchover/testdata/actions.yaml"}
	var out, errs bytes.Buffer
	env := &Env{Out: &out, Err: &errs, Version: "0.26.0"}
	if code := Main(context.Background(), append(plan, "--bind", "targetApi="+older), env); code != 1 ||
		!strings.Contains(out.String(), "the cluster of targetApi: the cluster runs Yoink! 0.24.0, whose CRDs do not take what this yoink 0.26.0 writes") {
		t.Fatalf("an older target: exit %d\n%s%s", code, out.String(), errs.String())
	}
	out.Reset()
	if code := Main(context.Background(), append(plan, "--bind", "targetApi="+serve(nil)), env); code != 0 {
		t.Fatalf("a target without Yoink!: exit %d\n%s%s", code, out.String(), errs.String())
	}
}

// switchover plan classifies the newest point of the plan's cluster-state data set when --point gives none, as a
// new run's early check does (exercise 3: a plan without --point said "problems none" of a newest point the run then
// refused). A point it cannot fetch is a problem that says how to give one; --point none classifies none.
func TestThePlanClassifiesTheNewestPointByDefault(t *testing.T) {
	plan := []string{"switchover", "plan", "--plan", "../switchover/testdata/fresh/plan.yaml", "--plan", "../switchover/testdata/actions.yaml"}
	var out, errs bytes.Buffer
	asked := 0
	env := &Env{In: strings.NewReader(""), Out: &out, Err: &errs, Getenv: func(string) string { return "" },
		Secret: func(string) (string, error) { asked++; return "", errors.New("no terminal") }}
	if code := Main(context.Background(), plan, env); code != 1 ||
		!strings.Contains(out.String(), "classify: the newest point of cluster-state/cluster-state (give --point <point>.tar, or --point none to classify none)") {
		t.Fatalf("no --point: exit %d\n%s%s", code, out.String(), errs.String())
	}
	if asked == 0 {
		t.Fatal("the plan fetched no point: it asked for no store key")
	}
	out.Reset()
	asked = 0
	if code := Main(context.Background(), append(plan, "--point", "none"), env); code != 0 || asked != 0 || strings.Contains(out.String(), "classify") {
		t.Fatalf("--point none: exit %d\n%s%s", code, out.String(), errs.String())
	}
}

// switchover status names a step that completed under an earlier plan, which a discard or a rollback took.
func TestStatusNamesAStepThatCompletedUnderAnEarlierPlan(t *testing.T) {
	dir := t.TempDir()
	journal := `{"version":1,"id":"sw-1","mode":"fresh","plan":{"name":"move","digest":"sha256:new"},"outcome":"Discarded",
"started":"2027-01-14T09:15:00Z","phases":[{"name":"provision","state":"Succeeded","steps":[
{"name":"switched-on","type":"action","state":"Succeeded","earlierPlan":"sha256:old"},
{"name":"other","type":"action","state":"Succeeded"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "switchover.json"), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := Main(context.Background(), []string{"switchover", "status", "--in", dir}, &Env{Out: &out, Err: &errs}); code != 0 {
		t.Fatalf("status: exit %d\n%s%s", code, out.String(), errs.String())
	}
	if !strings.Contains(out.String(), "switched-on                  Succeeded, under the earlier plan sha256:old\n") ||
		strings.Contains(out.String(), "other                        Succeeded,") {
		t.Fatalf("status:\n%s", out.String())
	}
}

// switchover status shows an abandoned run: who gave it up, when, and the effects left without their undo.
func TestStatusShowsAnAbandonedRun(t *testing.T) {
	dir := t.TempDir()
	journal := `{"version":1,"id":"sw-1","mode":"fresh","plan":{"name":"move"},"source":{"cluster":"a"},"target":{"cluster":"b"},
"outcome":"Abandoned","started":"2027-01-14T09:15:00Z","abandoned":{"by":"a person","at":"2027-01-14T10:00:00Z",
"leftEffects":["provision.first","restore.second"]}}`
	if err := os.WriteFile(filepath.Join(dir, "switchover.json"), []byte(journal), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	if code := Main(context.Background(), []string{"switchover", "status", "--in", dir}, &Env{Out: &out, Err: &errs}); code != 0 {
		t.Fatalf("status: exit %d\n%s%s", code, out.String(), errs.String())
	}
	for _, want := range []string{"a -> b, Abandoned\n", "abandoned by a person at 2027-01-14T10:00:00Z\n", "effects left without their undo: provision.first, restore.second\n"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status lacks %q:\n%s", want, out.String())
		}
	}
}

// switchover abandon takes the plan and the run's directory, and starts no run in a directory without one; it runs no
// container, so it needs no container engine.
func TestAbandonNeedsARunAndNoContainerEngine(t *testing.T) {
	dir := t.TempDir()
	args := []string{"switchover", "abandon", "--plan", "../switchover/testdata/fresh/plan.yaml", "--plan", "../switchover/testdata/actions.yaml", "--in", dir, "--leave-effects"}
	var out, errs bytes.Buffer
	t.Setenv("PATH", t.TempDir())
	if code := Main(context.Background(), args, &Env{Out: &out, Err: &errs}); code == 0 || !strings.Contains(errs.String()+out.String(), "holds no run to abandon") {
		t.Fatalf("abandon of an empty directory: exit %d\n%s%s", code, out.String(), errs.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "switchover.json")); err == nil {
		t.Fatal("abandon started a run")
	}
}
