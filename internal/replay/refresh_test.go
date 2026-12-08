package replay_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/kubeapi/kubeapitest"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
)

// renewEngine runs each step that mounts /bindings/targetWriter until its password file holds the renewed value, as
// a step does that outlives the token it started with.
type renewEngine struct {
	fakeEngine
	renewed int
}

func (r *renewEngine) Run(ctx context.Context, c replay.Container, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	for _, m := range c.Mounts {
		if m.Target != "/bindings/targetWriter" {
			continue
		}
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			if raw, _ := os.ReadFile(filepath.Join(m.Source, "password")); string(raw) == "renewed" {
				r.renewed++
				break
			}
		}
	}
	return r.fakeEngine.Run(ctx, c, stdin, stdout, stderr)
}

// A binding whose keys change while a step runs is renewed in the step's files, by the replay's Refresh, while each
// step's container that mounts it runs; the renewal ends with the step.
func TestARefreshedBindingIsRenewedWhileItsStepRuns(t *testing.T) {
	f := newFixture(t, nil)
	keys := map[string]string{"host": "db.example.com", "port": "5432", "dbname": "restored", "username": "u", "password": "p", "sslmode": "require"}
	renewed := map[string]string{}
	for k, v := range keys {
		renewed[k] = v
	}
	renewed["password"] = "renewed"
	refreshes := 0
	engine := &renewEngine{}
	report, err := replay.Replay(context.Background(), replay.Options{
		Point: f.point, Parent: t.TempDir(), Current: replaytest.Declarations(t, f.objs), Worker: f.worker, Engine: engine,
		Bindings: map[string]map[string]string{"targetWriter": keys, "targetReader": keys}, Values: map[string]string{"database": "restored"},
		Network: "lab", Out: io.Discard, Err: io.Discard,
		Refresh: map[string]func(context.Context, func(map[string]string) error){"targetWriter": func(ctx context.Context, write func(map[string]string) error) {
			refreshes++
			time.Sleep(50 * time.Millisecond)
			if err := write(renewed); err != nil {
				t.Error(err)
			}
			<-ctx.Done()
		}},
	})
	if err != nil || report.Outcome != replay.Succeeded {
		t.Fatalf("%v %+v", err, report)
	}
	if engine.renewed == 0 || engine.renewed != refreshes {
		t.Fatalf("%d steps saw the renewed keys of %d renewals", engine.renewed, refreshes)
	}
	for _, c := range engine.runs {
		if strings.Contains(c.Secrets["PGPASSWORD"], "renewed") {
			t.Fatal("the environment changed")
		}
	}
}

// tokenEngine runs each step that mounts /bindings/targetWriter until its token file holds another token than the
// one the step started with, as a step does that outlives the token it started with, and records the files it saw.
type tokenEngine struct {
	fakeEngine
	files   [][]string
	renewed int
}

func (r *tokenEngine) Run(ctx context.Context, c replay.Container, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	for _, m := range c.Mounts {
		if m.Target != "/bindings/targetWriter" {
			continue
		}
		entries, _ := os.ReadDir(m.Source)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		r.files = append(r.files, names)
		first, _ := os.ReadFile(filepath.Join(m.Source, "token"))
		for end := time.Now().Add(kubeapitest.Patience); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if now, _ := os.ReadFile(filepath.Join(m.Source, "token")); len(now) > 0 && string(now) != string(first) {
				r.renewed++
				break
			}
		}
	}
	return r.fakeEngine.Run(ctx, c, stdin, stdout, stderr)
}

// A Kubernetes API binding given as a kubeconfig, as `switchover run --bind` takes it, reaches the replay's steps as
// a switchover's do: the static keys server, ca.crt, a token valid now and expires, never the kubeconfig, and the
// token renewed in the step's files while the step runs.
func TestAKubeconfigBindingReachesTheStepsAsARenewedToken(t *testing.T) {
	f := newFixture(t, func(objs []*unstructured.Unstructured) {
		for _, o := range objs {
			if o.GetKind() == "ClusterRecoveryTargetProfile" || o.GetKind() == "RecoveryTargetProfile" {
				if _, found, _ := unstructured.NestedMap(o.Object, "spec", "bindings", "targetWriter"); found {
					_ = unstructured.SetNestedField(o.Object, "kubernetes-api", "spec", "bindings", "targetWriter", "configRef")
				}
			}
		}
	})
	format := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "backup.yoink-backup.org/v1alpha2", "kind": "ClusterBindingFormat",
		"metadata": map[string]any{"name": "kubernetes-api"}, "spec": map[string]any{},
	}}
	server := kubeapitest.NewServer(t)
	kubeconfig := map[string]string{"kubeconfig": server.Kubeconfig(t, time.Second)}
	reader := map[string]string{"host": "db.example.com", "port": "5432", "dbname": "restored", "username": "u", "password": "p", "sslmode": "require"}
	engine := &tokenEngine{}
	report, err := replay.Replay(context.Background(), replay.Options{
		Point: f.point, Parent: t.TempDir(), Current: replaytest.Declarations(t, append(f.objs, format)), Worker: f.worker, Engine: engine,
		Bindings: map[string]map[string]string{"targetWriter": kubeconfig, "targetReader": reader}, Values: map[string]string{"database": "restored"},
		Network: "lab", Out: io.Discard, Err: io.Discard,
	})
	if err != nil || report.Outcome != replay.Succeeded {
		t.Fatalf("%v %+v", err, report)
	}
	if len(engine.files) == 0 || engine.renewed != len(engine.files) {
		t.Fatalf("%d steps saw a renewed token of %d", engine.renewed, len(engine.files))
	}
	for _, files := range engine.files {
		if strings.Join(files, ",") != "ca.crt,expires,server,token" {
			t.Fatalf("a step's binding files: %v", files)
		}
	}
}
