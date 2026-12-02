package externalpoints_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// certMapping is the copy's mapping with its certificate as a file output, as a client of the copy reads it.
func certMapping() externalpoints.CopyMapping {
	m := guardedMapping
	state := *m.State
	state.FileOutputs = map[string]externalpoints.FileOutput{"ca": {From: "cert.json"}}
	m.State = &state
	return m
}

// copyWithCert writes what the restore steps before a client of the copy wrote: the copy, its state and its
// certificate.
func copyWithCert(t *testing.T) string {
	t.Helper()
	work := t.TempDir()
	for name, body := range map[string]string{"copy.json": copyMade, "ready.json": copyPrivate, "cert.json": `"-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"`} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return work
}

// A restore step may write files of the copy's values before its tool starts, such as the copy's certificate for a
// client of the copy that reads it from a file: its program fills $(copy.outputs.<name>) as it does in the arguments.
// A step that names the copy only in a file still runs only right after an inspect showed this run's copy, and a file
// that names a value nobody gave the step, such as a run secret or an item's field, refuses the step before its tool
// starts.
func TestARestoreStepWritesFilesOfTheCopysValues(t *testing.T) {
	mapping := certMapping()
	dir := t.TempDir()
	externalpoints.FileRoots = []string{dir}
	defer func() { externalpoints.FileRoots = nil }()
	ca := filepath.Join(dir, "ca.pem")
	step := func(record string, files map[string]string) externalpoints.ActionPlan {
		return externalpoints.ActionPlan{Action: "restore", Step: "restore-5", Copy: &mapping, CopyName: copyName, Files: files,
			StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "grant"}, Env: map[string]string{"LIST_TOOL": ca, "TOOL_ARGS": record}}}
	}
	guard := func(t *testing.T, work string) {
		t.Helper()
		g := inspectStep(t, "restore-5", "restore", inspected, "")
		g.Copy = &mapping
		if _, err := run(t, g, work); err != nil {
			t.Fatal(err)
		}
	}
	failed := func(t *testing.T, work string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(work, ".yoink", "failed.json"))
		if os.IsNotExist(err) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	t.Run("the copy's certificate", func(t *testing.T) {
		work := copyWithCert(t)
		record, called := calls(t)
		guard(t, work)
		var stdout bytes.Buffer
		if err := externalpoints.RunAction(t.Context(), step(record, map[string]string{ca: "$(copy.outputs.ca)"}), work, &stdout, io.Discard, time.Now); err != nil || failed(t, work) != "" {
			t.Fatalf("%v, %s", err, failed(t, work))
		}
		if len(called()) != 1 || !strings.Contains(stdout.String(), "MIIB") {
			t.Fatalf("the tool read %q, calls %q", stdout.String(), called())
		}
	})
	t.Run("without an inspect", func(t *testing.T) {
		work := copyWithCert(t)
		record, called := calls(t)
		if err := externalpoints.RunAction(t.Context(), step(record, map[string]string{ca: "$(copy.outputs.ca)"}), work, io.Discard, io.Discard, time.Now); err != nil {
			t.Fatal(err)
		}
		if got := failed(t, work); !strings.Contains(got, "no inspect") || len(called()) != 0 {
			t.Fatalf("the step ran unguarded: %s, calls %q", got, called())
		}
		if !externalpoints.NamesCopy(externalpoints.StepPlan{Exec: []string{"grant"}}, map[string]string{ca: "$(copy.outputs.ca)"}) {
			t.Fatal("a step that names the copy in a file does not count as naming it")
		}
	})
	for name, content := range map[string]string{"a run secret": "password=$(run.password)", "an item's field": "$(each.db.name)", "an output the copy lacks": "$(copy.outputs.key)"} {
		t.Run(name, func(t *testing.T) {
			work := copyWithCert(t)
			record, called := calls(t)
			guard(t, work)
			_ = os.Remove(ca) // an earlier case's
			if err := externalpoints.RunAction(t.Context(), step(record, map[string]string{ca: content}), work, io.Discard, io.Discard, time.Now); err != nil {
				t.Fatal(err)
			}
			if got := failed(t, work); !strings.Contains(got, strings.TrimSuffix(strings.SplitN(content, "$(", 2)[1], ")")) || len(called()) != 0 {
				t.Fatalf("the step started: %s, calls %q", got, called())
			}
			if _, err := os.Stat(ca); err == nil {
				t.Fatal("the file was written")
			}
		})
	}
}

// A step's where may name a boolean field, which reads as its JSON text, and whereAll adds conditions of the same form
// that an item must meet as well: the step runs for the databases its maker does not manage, but never its own.
func TestAStepRunsForTheItemsThatMeetEveryCondition(t *testing.T) {
	work := t.TempDir()
	dbs := `[{"name": "rdb", "managed": true}, {"name": "orders", "managed": true}, {"name": "relay", "managed": false},
		{"name": "relay_old", "managed": false}, {"name": "template", "managed": false}]`
	if err := os.WriteFile(filepath.Join(work, "dbs.json"), []byte(dbs), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		where    *externalpoints.ItemMatch
		whereAll []externalpoints.ItemMatch
		want     string
	}{
		"managed":     {&externalpoints.ItemMatch{Path: "managed", Equals: "true"}, []externalpoints.ItemMatch{{Path: "name", NotEquals: "rdb"}}, "orders"},
		"not managed": {&externalpoints.ItemMatch{Path: "managed", Equals: "false"}, nil, "relay|relay_old|template"},
		"every condition": {nil, []externalpoints.ItemMatch{{Path: "managed", NotEquals: "true"}, {Path: "name", Prefix: "relay"}, {Path: "name", NotEquals: "relay_old"}},
			"relay"},
	} {
		t.Run(name, func(t *testing.T) {
			record, called := calls(t)
			plan := externalpoints.ActionPlan{Action: "restore", Step: "restore-8",
				StepPlan: externalpoints.StepPlan{ForEach: &externalpoints.ForEach{From: "dbs.json", As: "db", Where: tc.where, WhereAll: tc.whereAll},
					Exec: []string{tool(t), "$(each.db.name)"}, Env: map[string]string{"LIST_TOOL": "echo", "TOOL_ARGS": record}}}
			if _, err := run(t, plan, work); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(called(), "|"); got != tc.want {
				t.Fatalf("ran for %q, want %q", got, tc.want)
			}
		})
	}
}

// A restore step that sets a database's grants as its owner gets the owner's run secret in its environment, where a
// client reads its password from, and the value stays out of everything the step leaves even when its tool fails and
// prints its arguments and environment: its standard error, the step's failure, which names the item, and the run's
// report, which a Restore's status reads.
func TestAFailingStepForEachItemShowsNoRunSecret(t *testing.T) {
	t.Setenv(externalpoints.RunSecretEnv("ownerpassword"), runSecret)
	work := t.TempDir()
	for name, body := range map[string]string{"copy.json": copyMade, "ready.json": copyPrivate,
		"dbs.json": `[{"name": "relay", "owner": "relay_admin", "managed": false}]`} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record, called := calls(t)
	plan := externalpoints.ActionPlan{Action: "restore", Step: "restore-12", CopyName: copyName, RunSecrets: []string{"ownerpassword"},
		Failures: []failure.Declared{{Class: "AuthenticationFailed", Pattern: "called with"}},
		StepPlan: externalpoints.StepPlan{ForEach: &externalpoints.ForEach{From: "dbs.json", As: "db", Where: &externalpoints.ItemMatch{Path: "managed", Equals: "false"}},
			Exec: []string{tool(t), "--dbname=$(each.db.name)", "--username=$(each.db.owner)"},
			Env:  map[string]string{"LIST_TOOL": "echo-fail", "PW": "$(run.ownerpassword)", "TOOL_ARGS": record}}}
	stderr, err := run(t, plan, work)
	if err != nil {
		t.Fatal(err)
	}
	if c := called(); len(c) != 1 || c[0] != "--dbname=relay --username=relay_admin" {
		t.Fatalf("calls %q", c)
	}
	raw, _ := os.ReadFile(filepath.Join(work, ".yoink", "failed.json"))
	var failed externalpoints.StepFailure
	if err := json.Unmarshal(raw, &failed); err != nil || failed.Class != "AuthenticationFailed" || !strings.Contains(failed.Message, "relay") {
		t.Fatalf("the failure: %+v (%v)", failed, err)
	}
	var out bytes.Buffer
	_ = externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &copyMapping, CopyName: copyName}, work, &out)
	rep, err := externalpoints.ReadRunReport(bytes.NewReader(out.Bytes()))
	if err != nil || rep.Failed == nil || !strings.Contains(rep.Failed.Message, "relay") {
		t.Fatalf("the report: %+v (%v)", rep, err)
	}
	for what, written := range map[string]string{"standard error": stderr, "the failure": string(raw), "the report": out.String()} {
		if strings.Contains(written, runSecret) || strings.Contains(written, runSecret[:16]) {
			t.Fatalf("the secret shows in %s: %s", what, written)
		}
	}
	if !strings.Contains(stderr, "PW=[redacted]") {
		t.Fatalf("the tool's words are lost: %q", stderr)
	}
}
