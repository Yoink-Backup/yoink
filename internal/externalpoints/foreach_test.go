package externalpoints_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// A restore or close step with forEach runs once per item of a list an earlier step wrote, with the item's fields as
// $(each.<as>.<path>); where leaves items out, an empty list runs nothing, and the first failure ends the step.
func TestAStepRunsOncePerItemOfAList(t *testing.T) {
	dbs := `[{"name": "rdb", "managed": true}, {"name": "orders", "owner": {"name": "app"}}, {"name": "carts", "owner": {"name": "app"}}]`
	setup := func(t *testing.T, list string) (string, string, func() []string) {
		t.Helper()
		work := t.TempDir()
		if list != "" {
			if err := os.WriteFile(filepath.Join(work, "dbs.json"), []byte(list), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		record, called := calls(t)
		return work, record, called
	}
	each := func(record, tool string) externalpoints.ActionPlan {
		return externalpoints.ActionPlan{Action: "close", Step: "close-1", CopyName: copyName, CopyID: "copy-1",
			StepPlan: externalpoints.StepPlan{ForEach: &externalpoints.ForEach{From: "dbs.json", As: "db", Where: &externalpoints.ItemMatch{Path: "name", NotEquals: "rdb"}},
				Exec: []string{tool, "privilege", "set", "database-name=$(each.db.name)", "owner=$(each.db.owner.name)"},
				Env:  map[string]string{"LIST_TOOL": "echo", "TOOL_ARGS": record, "DB": "$(each.db.name)"}}}
	}
	guard := func(work string) {
		t.Helper()
		g := inspectStep(t, "close-1", "close", inspected, "")
		g.Copy, g.CopyID = nil, "copy-1"
		if _, err := run(t, g, work); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("once per item", func(t *testing.T) {
		work, record, called := setup(t, dbs)
		guard(work)
		if _, err := run(t, each(record, tool(t)), work); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(called(), "|"); got != "privilege set database-name=orders owner=app|privilege set database-name=carts owner=app" {
			t.Fatalf("calls: %s", got)
		}
	})
	t.Run("an empty list", func(t *testing.T) {
		work, record, called := setup(t, `[]`)
		guard(work)
		if _, err := run(t, each(record, tool(t)), work); err != nil || len(called()) != 0 {
			t.Fatalf("%v, calls %q", err, called())
		}
	})
	t.Run("the first failure ends it", func(t *testing.T) {
		work, record, called := setup(t, dbs)
		guard(work)
		p := each(record, tool(t))
		p.Env["LIST_TOOL"] = "fail"
		if _, err := run(t, p, work); err == nil || len(called()) != 1 {
			t.Fatalf("%v, calls %q", err, called())
		}
	})
	t.Run("a list no earlier step wrote", func(t *testing.T) {
		work, record, called := setup(t, "")
		guard(work)
		if _, err := run(t, each(record, tool(t)), work); err == nil || !strings.Contains(err.Error(), "dbs.json") || len(called()) != 0 {
			t.Fatalf("%v, calls %q", err, called())
		}
	})
	t.Run("a field an item lacks", func(t *testing.T) {
		work, record, called := setup(t, `[{"name": "orders"}]`)
		guard(work)
		if _, err := run(t, each(record, tool(t)), work); err == nil || !strings.Contains(err.Error(), "each.db.owner.name") || len(called()) != 0 {
			t.Fatalf("%v, calls %q", err, called())
		}
	})
	t.Run("the placeholder outside forEach", func(t *testing.T) {
		work, record, called := setup(t, dbs)
		guard(work)
		p := each(record, tool(t))
		p.ForEach = nil
		if _, err := run(t, p, work); err == nil || len(called()) != 0 {
			t.Fatalf("%v, calls %q", err, called())
		}
	})
	_ = time.Now
}
