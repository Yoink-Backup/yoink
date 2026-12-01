package replay_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/replay"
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
		Point: f.point, Parent: t.TempDir(), Current: declarations(t, f.objs), Worker: f.worker, Engine: engine,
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
