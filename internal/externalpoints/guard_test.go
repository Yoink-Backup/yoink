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

// guardedMapping is copyMapping with the inspect declaration: the inspect step's file names the object it read.
var guardedMapping = copyMapping

// calls is a file the fake tool appends each call's arguments to.
func calls(t *testing.T) (string, func() []string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "calls")
	return path, func() []string {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
}

// guardedStep is a step of action that prints answer into stdout, recording its call in record.
func guardedStep(t *testing.T, action, step, answer, stdout, record string, args ...string) externalpoints.ActionPlan {
	t.Helper()
	plan := provider(t, action, step, answer, stdout, args...)
	plan.Copy = &guardedMapping
	if record != "" {
		plan.Env["TOOL_ARGS"] = record
	}
	return plan
}

// inspectStep is the inspect step the platform runs right before the step it guards, here printing answer.
func inspectStep(t *testing.T, guards, guardsAction, answer, record string) externalpoints.ActionPlan {
	t.Helper()
	plan := guardedStep(t, externalpoints.ActionInspect, "inspect-"+guards, answer, "/work/inspected.json", record, "instance", "get", "$(copy.id)")
	plan.Guards, plan.GuardsAction, plan.Inspect = guards, guardsAction, guardedMapping.Inspect
	return plan
}

func run(t *testing.T, plan externalpoints.ActionPlan, work string) (string, error) {
	t.Helper()
	var stderr bytes.Buffer
	err := externalpoints.RunAction(t.Context(), plan, work, os.Stdout, &stderr, time.Now)
	return stderr.String(), err
}

// A restore step that names the copy runs only right after the inspect step showed, at the maker, the object of the
// copy's ID under this run's name. An inspect that finds a foreign object behind the ID, or no inspect at all,
// refuses the step, and its tool is never started.
func TestARestoreStepThatNamesTheCopyRunsOnlyAfterAnInspectShowsThisRunsCopy(t *testing.T) {
	foreign := `{"id": "copy-1", "name": "orders"}` // the ID resolves to a live store
	own := `{"id": "copy-1", "name": "` + copyName + `"}`
	for name, tc := range map[string]struct {
		inspected string // "" runs no inspect
		refused   string
	}{
		"this run's copy":   {own, ""},
		"a foreign object":  {foreign, "not this run's copy"},
		"another ID":        {`{"id": "live-1", "name": "` + copyName + `"}`, "not this run's copy"},
		"no inspect result": {"", "no inspect"},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			record, called := calls(t)
			if _, err := run(t, guardedStep(t, "restore", "restore-1", copyMade, "/work/copy.json", record), work); err != nil {
				t.Fatal(err)
			}
			if tc.inspected != "" {
				if _, err := run(t, inspectStep(t, "restore-2", "restore", tc.inspected, record), work); err != nil {
					t.Fatalf("a restore's inspect ends its container softly: %v", err)
				}
			}
			if _, err := run(t, guardedStep(t, "restore", "restore-2", copyPublic, "/work/public.json", record, "endpoint", "delete", "$(copy.id)"), work); err != nil {
				t.Fatal(err)
			}
			got, failed := guardedReport(t, work)
			deleted := strings.Contains(strings.Join(called(), "\n"), "endpoint delete")
			if tc.refused == "" {
				if failed != nil || !deleted || got.Copy == nil {
					t.Fatalf("the guarded step did not run: %v, calls %q", failed, called())
				}
				if c := called(); c[len(c)-2] != "instance get copy-1" {
					t.Fatalf("the inspect did not read the copy by its ID: %q", c)
				}
				return
			}
			if deleted {
				t.Fatalf("the tool ran for what the inspect did not show as this run's copy: %q", called())
			}
			if failed == nil || got.Failed == nil || !strings.Contains(got.Failed.Message, tc.refused) {
				t.Fatalf("report: %+v, %v", got.Failed, failed)
			}
			// the copy made so far is still reported, so it is released
			if got.Copy == nil || got.Copy.ID != "copy-1" {
				t.Fatalf("copy: %+v", got.Copy)
			}
		})
	}
}

func guardedReport(t *testing.T, work string) (externalpoints.RunReport, error) {
	t.Helper()
	var out bytes.Buffer
	failed := externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &guardedMapping, CopyName: copyName}, work, &out)
	got, err := externalpoints.ReadRunReport(&out)
	if err != nil {
		t.Fatalf("the report does not read back: %v", err)
	}
	return got, failed
}

// A release or close step runs only right after the inspect step showed the recorded copy's ID under this run's name;
// an inspect that shows another object fails its container, and the step itself refuses without a fresh inspect of
// its own: one inspect never covers a second step.
func TestAReleaseOrCloseRunsOnlyAfterAnInspectShowsThisRunsCopy(t *testing.T) {
	own := `{"id": "copy-1", "name": "` + copyName + `"}`
	for _, action := range []string{externalpoints.ActionRelease, externalpoints.ActionClose} {
		step := func(record string) externalpoints.ActionPlan {
			plan := guardedStep(t, action, action+"-1", `{}`, "", record, "instance", "delete", "copy-1")
			plan.Copy, plan.CopyID = nil, "copy-1"
			return plan
		}
		inspect := func(answer, record string) externalpoints.ActionPlan {
			plan := inspectStep(t, action+"-1", action, answer, record)
			plan.Copy, plan.CopyID = nil, "copy-1"
			return plan
		}
		t.Run(action+" of a foreign object", func(t *testing.T) {
			work := t.TempDir()
			record, called := calls(t)
			if _, err := run(t, inspect(`{"id": "copy-1", "name": "orders"}`, record), work); err == nil || !strings.Contains(err.Error(), "not this run's copy") {
				t.Fatalf("the inspect of a foreign object: %v", err)
			}
			// were the step started anyway, it refuses on its own
			if _, err := run(t, step(record), work); err == nil || !strings.Contains(err.Error(), "no inspect") {
				t.Fatalf("the step after a failed inspect: %v", err)
			}
			if c := called(); len(c) != 1 || strings.Contains(c[0], "delete") {
				t.Fatalf("the tool ran: %q", c)
			}
		})
		t.Run(action+" without an inspect", func(t *testing.T) {
			record, called := calls(t)
			if _, err := run(t, step(record), t.TempDir()); err == nil || !strings.Contains(err.Error(), "no inspect") {
				t.Fatalf("a step without an inspect: %v", err)
			}
			if c := called(); len(c) != 0 {
				t.Fatalf("the tool ran: %q", c)
			}
		})
		t.Run(action+" of this run's copy", func(t *testing.T) {
			work := t.TempDir()
			record, called := calls(t)
			if _, err := run(t, inspect(own, record), work); err != nil {
				t.Fatal(err)
			}
			if _, err := run(t, step(record), work); err != nil {
				t.Fatal(err)
			}
			if c := called(); len(c) != 2 || c[0] != "instance get copy-1" || c[1] != "instance delete copy-1" {
				t.Fatalf("calls: %q", c)
			}
			// the inspect was used up: a second step needs its own
			if _, err := run(t, step(record), work); err == nil || !strings.Contains(err.Error(), "no inspect") {
				t.Fatalf("a second step on one inspect: %v", err)
			}
		})
	}
}

// Restore steps after the one that wrote the copy's state file read the copy's outputs from that file as it stands
// right before them, and a step may write the state file again, so the next one reads it anew. A step that names an
// output the file does not hold yet never starts its tool, and the copy's own file is never written twice.
func TestRestoreStepsReadTheCopysOutputsFromItsStateFileAsItStands(t *testing.T) {
	own := `{"id": "copy-1", "name": "` + copyName + `"}`
	publicWithID := `{"id": "copy-1", "endpoints": [{"id": "ep-public", "ip": "203.0.113.7", "port": 5432, "public": {}}]}`
	mapping := guardedMapping
	state := *mapping.State
	state.Outputs = map[string]string{"host": "endpoints.0.ip", "endpoint": "endpoints.0.id"}
	mapping.State = &state
	step := func(t *testing.T, name, answer, stdout, record string, args ...string) externalpoints.ActionPlan {
		plan := guardedStep(t, "restore", name, answer, stdout, record, args...)
		plan.Copy = &mapping
		return plan
	}
	guard := func(t *testing.T, name, record string) externalpoints.ActionPlan {
		plan := inspectStep(t, name, "restore", own, record)
		plan.Copy = &mapping
		return plan
	}

	t.Run("read as the file stands", func(t *testing.T) {
		work := t.TempDir()
		record, called := calls(t)
		for _, plan := range []externalpoints.ActionPlan{
			step(t, "restore-1", copyMade, "/work/copy.json", record),
			guard(t, "restore-2", record),
			step(t, "restore-2", publicWithID, "/work/ready.json", record, "instance", "get", "$(copy.id)"),
			guard(t, "restore-3", record),
			step(t, "restore-3", `{}`, "", record, "endpoint", "delete", "$(copy.outputs.endpoint)"),
			guard(t, "restore-4", record),
			step(t, "restore-4", copyPrivate, "/work/ready.json", record, "instance", "get", "$(copy.id)"),
			guard(t, "restore-5", record),
			step(t, "restore-5", `{}`, "", record, "check", "host=$(copy.outputs.host)"),
		} {
			if _, err := run(t, plan, work); err != nil {
				t.Fatal(err)
			}
		}
		got, failed := guardedReport(t, work)
		if failed != nil || got.Copy == nil || got.Copy.Public {
			t.Fatalf("report: %+v, %v", got, failed)
		}
		// the private endpoint's host, as the file read again shows it
		host := got.Copy.Outputs["host"]
		if host == "" || strings.Contains(publicWithID, host) {
			t.Fatalf("host %q", host)
		}
		c := strings.Join(called(), "\n")
		if !strings.Contains(c, "endpoint delete ep-public") || !strings.Contains(c, "check host="+host) {
			t.Fatalf("calls: %s", c)
		}
	})

	t.Run("an output the file does not hold yet", func(t *testing.T) {
		work := t.TempDir()
		record, called := calls(t)
		for _, plan := range []externalpoints.ActionPlan{
			step(t, "restore-1", copyMade, "/work/copy.json", record),
			guard(t, "restore-2", record),
			step(t, "restore-2", `{}`, "", record, "endpoint", "delete", "$(copy.outputs.endpoint)"),
		} {
			if _, err := run(t, plan, work); err != nil {
				t.Fatal(err)
			}
		}
		got, failed := guardedReport(t, work)
		if failed == nil || got.Failed == nil || got.Failed.Step != "restore-2" || !strings.Contains(got.Failed.Message, "$(copy.outputs.endpoint)") {
			t.Fatalf("report: %+v, %v", got.Failed, failed)
		}
		if strings.Contains(strings.Join(called(), "\n"), "endpoint delete") {
			t.Fatalf("the tool ran: %q", called())
		}
	})

	t.Run("the copy's own file is written once", func(t *testing.T) {
		work := t.TempDir()
		record, _ := calls(t)
		for _, plan := range []externalpoints.ActionPlan{
			step(t, "restore-1", copyMade, "/work/copy.json", record),
			guard(t, "restore-2", record),
			step(t, "restore-2", `{"id": "live-1", "name": "`+copyName+`"}`, "/work/copy.json", record, "instance", "get", "$(copy.id)"),
		} {
			if _, err := run(t, plan, work); err != nil {
				t.Fatal(err)
			}
		}
		got, failed := guardedReport(t, work)
		if failed == nil || got.Failed == nil || !strings.Contains(got.Failed.Message, "exists already") || got.Copy == nil || got.Copy.ID != "copy-1" {
			t.Fatalf("report: %+v, %v", got, failed)
		}
	})
}
