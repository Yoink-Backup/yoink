package externalpoints_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

const holdCopyName = "yoink-copy-000000000001"

// holdClock is a fake clock whose sleep advances it, calling each time the step's own hook, such as one that writes
// the copy's file partway through the hold.
type holdClock struct {
	now    time.Time
	slept  time.Duration
	during func(at time.Duration)
}

func (c *holdClock) clock() time.Time { return c.now }

func (c *holdClock) sleep(d time.Duration) {
	c.now = c.now.Add(d)
	c.slept += d
	if c.during != nil {
		c.during(c.slept)
	}
}

func holdPlan() externalpoints.HoldPlan {
	return externalpoints.HoldPlan{Copy: &externalpoints.CopyMapping{From: "copy.json", ID: "id", Name: "name"}, CopyName: holdCopyName, Seconds: 30}
}

func runHold(t *testing.T, work string, c *holdClock) string {
	t.Helper()
	var out bytes.Buffer
	if err := externalpoints.RunHold(t.Context(), holdPlan(), work, &out, c.clock, c.sleep); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// A hold names the copy it holds for once, as soon as it reads the copy's file, and always holds its full time.
func TestAHoldNamesItsCopyOnceAndHoldsItsTime(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "copy.json"), []byte(`{"id": "copy-1", "name": "`+holdCopyName+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &holdClock{now: time.Date(2026, 12, 3, 1, 48, 58, 0, time.UTC)}
	out := runHold(t, work, c)
	got, ok := externalpoints.ReadHold(strings.NewReader(out), holdCopyName)
	if !ok || got.ID != "copy-1" || strings.Count(out, "yoink-hold ") != 1 {
		t.Fatalf("the hold's output: %q", out)
	}
	if c.slept != 30*time.Second {
		t.Fatalf("held %s", c.slept)
	}
}

// A copy whose file appears during the hold is named then; the hold still ends at its time, not later.
func TestAHoldNamesACopyThatAppearsDuringIt(t *testing.T) {
	work := t.TempDir()
	c := &holdClock{now: time.Date(2026, 12, 3, 1, 48, 58, 0, time.UTC)}
	c.during = func(at time.Duration) {
		if at == 5*time.Second {
			_ = os.WriteFile(filepath.Join(work, "copy.json"), []byte(`{"id": "copy-1", "name": "`+holdCopyName+`"}`), 0o600)
		}
	}
	out := runHold(t, work, c)
	if _, ok := externalpoints.ReadHold(strings.NewReader(out), holdCopyName); !ok || strings.Count(out, "yoink-hold ") != 1 || c.slept != 30*time.Second {
		t.Fatalf("the hold's output %q after %s", out, c.slept)
	}
}

// A hold that cannot read the copy, because no file names it or the file names another copy, names nothing and still
// ends after its time, so the restore goes on; after a step that failed it names nothing and ends at once.
func TestAHoldWithoutItsCopyNamesNothingAndEnds(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no file":        {},
		"another copy":   {"copy.json": `{"id": "live-1", "name": "orders"}`},
		"a failed step":  {"copy.json": `{"id": "copy-1", "name": "` + holdCopyName + `"}`, ".yoink/failed.json": `{"step": "restore-3", "message": "exit status 1"}`},
		"no JSON at all": {"copy.json": `not json`},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			for f, content := range files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(work, f)), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(work, f), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c := &holdClock{now: time.Date(2026, 12, 3, 1, 48, 58, 0, time.UTC)}
			if out := runHold(t, work, c); out != "" {
				t.Fatalf("the hold printed %q", out)
			}
			// after a failed step nothing acts on the copy any more, so there is nothing to hold for
			want := 30 * time.Second
			if name == "a failed step" {
				want = 0
			}
			if c.slept != want {
				t.Fatalf("held %s, want %s", c.slept, want)
			}
		})
	}
}
