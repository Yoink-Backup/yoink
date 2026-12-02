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
	plan := []string{"switchover", "plan", "--plan", "../switchover/testdata/fresh/plan.yaml", "--plan", "../switchover/testdata/actions.yaml"}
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
