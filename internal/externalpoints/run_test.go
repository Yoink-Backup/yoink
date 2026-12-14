package externalpoints_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// TestMain lets the test binary stand in for a provider's tool: with LIST_TOOL set it prints that file, or fails.
// With TOOL_ARGS set it first appends its arguments as one line to that file, so a test sees whether, and with what,
// a step started its tool.
func TestMain(m *testing.M) {
	if calls := os.Getenv("TOOL_ARGS"); calls != "" {
		f, err := os.OpenFile(calls, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			os.Exit(6)
		}
		fmt.Fprintln(f, strings.Join(os.Args[1:], " "))
		f.Close()
	}
	if env := os.Getenv("TOOL_ENV"); env != "" {
		// what the tool was given as PW, the variable a test hands a value through
		if err := os.WriteFile(env, []byte(os.Getenv("PW")), 0o600); err != nil {
			os.Exit(6)
		}
	}
	switch tool := os.Getenv("LIST_TOOL"); {
	case tool == "fail":
		fmt.Fprintln(os.Stderr, "the provider refused the key")
		os.Exit(3)
	case tool == "echo" || tool == "echo-fail":
		// a tool that repeats what it was given, as some do in their messages
		fmt.Fprintf(os.Stderr, "called with %s, PW=%s\n", strings.Join(os.Args[1:], " "), os.Getenv("PW"))
		if tool == "echo-fail" {
			os.Exit(3)
		}
		fmt.Printf(`{"args": %q, "pw": %q, "inherited": %q}`, strings.Join(os.Args[1:], " "), os.Getenv("PW"), os.Getenv("YOINK_RUN_PASSWORD"))
		os.Exit(0)
	case tool == "busy":
		// a tool whose resource is being deleted the first BUSY_FAILS times it is asked, counted in BUSY_COUNT
		raw, _ := os.ReadFile(os.Getenv("BUSY_COUNT"))
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		n++
		if os.WriteFile(os.Getenv("BUSY_COUNT"), []byte(strconv.Itoa(n)), 0o600) != nil {
			os.Exit(6)
		}
		if fails, _ := strconv.Atoi(os.Getenv("BUSY_FAILS")); n <= fails {
			fmt.Fprintln(os.Stderr, "Error: resource "+os.Getenv("BUSY_ID")+" is in a transient state 'deleting'")
			os.Exit(1)
		}
		fmt.Printf(`{"id": %q}`, os.Getenv("BUSY_ID"))
		os.Exit(0)
	case tool == "hang":
		time.Sleep(time.Minute)
		os.Exit(5)
	case tool != "":
		raw, err := os.ReadFile(tool)
		if err != nil {
			os.Exit(4)
		}
		fmt.Fprintln(os.Stderr, "a warning the tool prints beside its output")
		os.Stdout.Write(raw)
		os.Exit(0)
	}
	// The provider subprocesses exit synchronously. Avoid the race runtime's
	// one-second exit delay on each invocation, preserving explicit race settings.
	if _, set := os.LookupEnv("GORACE"); !set {
		if err := os.Setenv("GORACE", "atexit_sleep_ms=0"); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

func tool(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// A list step's standard output becomes its file whole, the tool's warnings stay out of it, and the report the Job
// ends with reads back as the same listing.
func TestAListStepsOutputBecomesItsFileAndTheReportReadsBack(t *testing.T) {
	work := t.TempDir()
	src := t.TempDir()
	for name, body := range map[string]string{"snapshots.json": snapshots, "instances.json": instances} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		plan := externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": filepath.Join(src, name)}, Stdout: "/work/" + name}
		if err := externalpoints.RunStep(t.Context(), plan, work, &stderr, nil); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(work, name))
		if err != nil || string(got) != body {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
		if !strings.Contains(stderr.String(), "a warning") {
			t.Fatalf("the tool's standard error is lost: %q", stderr.String())
		}
		if err := externalpoints.RunStep(t.Context(), plan, work, &stderr, nil); err == nil {
			t.Fatal("a step replaced an existing file")
		}
	}
	var report bytes.Buffer
	if err := externalpoints.Report(mapping, work, &report); err != nil {
		t.Fatal(err)
	}
	got, err := externalpoints.ReadReport(&report)
	if err != nil || !reflect.DeepEqual(got, listing(t)) {
		t.Fatalf("%+v, %v", got, err)
	}
}

// A tool that fails leaves no file, and a step writes nowhere but below the work directory.
func TestAFailedListStepLeavesNoFile(t *testing.T) {
	work := t.TempDir()
	var stderr bytes.Buffer
	err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": "fail"}, Stdout: "/work/snapshots.json"}, work, &stderr, nil)
	if err == nil || !strings.Contains(stderr.String(), "refused the key") {
		t.Fatalf("%v, %q", err, stderr.String())
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Fatalf("a failed step left %v", entries)
	}
	if err := externalpoints.Report(mapping, work, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "snapshots.json") {
		t.Fatalf("a report without the steps' files: %v", err)
	}
	for _, name := range []string{"../escape.json", "/etc/passwd", ""} {
		if err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Stdout: name}, work, &stderr, nil); err == nil {
			t.Fatalf("a step wrote to %q", name)
		}
	}
}

// A report cut short, or changed on its way, is no listing.
func TestAReportCutShortIsNoListing(t *testing.T) {
	var report bytes.Buffer
	if err := externalpoints.WriteReport(listing(t), &report); err != nil {
		t.Fatal(err)
	}
	whole := report.String()
	lines := strings.SplitAfter(whole, "\n")
	for name, cut := range map[string]string{
		"without its last line": strings.Join(lines[:len(lines)-2], ""),
		"without a point":       strings.Join(lines[1:], ""),
		"with other bytes":      strings.Replace(whole, "db-1", "db-9", 1),
		"empty":                 "",
	} {
		if _, err := externalpoints.ReadReport(strings.NewReader(cut)); err == nil {
			t.Fatalf("a report %s reads as a listing", name)
		}
	}
	var empty bytes.Buffer
	if err := externalpoints.WriteReport(externalpoints.Listing{}, &empty); err != nil {
		t.Fatal(err)
	}
	if l, err := externalpoints.ReadReport(&empty); err != nil || len(l.Points) != 0 {
		t.Fatalf("an empty listing's report: %+v, %v", l, err)
	}
}

// A report is read from its container's log, where the program's own diagnostics stand beside it, such as its start-up
// line about the memory limit or a later warning: only the report's own marked lines are read. A marked line that is
// no record still fails the report.
func TestAReportReadsBackBesideTheProgramsOtherLines(t *testing.T) {
	var report bytes.Buffer
	if err := externalpoints.WriteReport(listing(t), &report); err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(report.String(), "\n"), "\n")
	var log strings.Builder
	log.WriteString("yoink: soft memory limit 57 MiB, 90% of the container's\n")
	for i, line := range lines {
		log.WriteString(line)
		if i == 0 {
			log.WriteString("yoink: warning: something worth saying\n{\"point\": \"a line that looks like JSON but is no record of the report\"}\n\n")
		}
	}
	log.WriteString("\nyoink: done\n")
	got, err := externalpoints.ReadReport(strings.NewReader(log.String()))
	if err != nil || !reflect.DeepEqual(got, listing(t)) {
		t.Fatalf("%+v, %v", got, err)
	}
	// a marked line that is no record fails
	broken := strings.Replace(report.String(), "{", "{broken", 1)
	if _, err := externalpoints.ReadReport(strings.NewReader(broken)); err == nil || !strings.Contains(err.Error(), "no JSON") {
		t.Fatalf("a broken record: %v", err)
	}
	// so does a report whose marked lines were cut short
	if _, err := externalpoints.ReadReport(strings.NewReader(lines[0])); err == nil {
		t.Fatal("a report cut short read back")
	}
	// and a run's report reads the same way
	var run bytes.Buffer
	if err := externalpoints.WriteRunReport(externalpoints.RunReport{Copy: &externalpoints.Copy{ID: "copy-1", Name: "yoink-copy-0a1b2c3d4e5f"}}, &run); err != nil {
		t.Fatal(err)
	}
	if r, err := externalpoints.ReadRunReport(strings.NewReader("yoink: soft memory limit 57 MiB, 90% of the container's\n" + run.String())); err != nil || r.Copy == nil || r.Copy.ID != "copy-1" {
		t.Fatalf("a run's report: %+v, %v", r, err)
	}
}

// A list step may run once for each item of a list an earlier step wrote, such as each listed copy, the items picked
// by a prefix of their name: its file then maps each item's key to what the tool printed for it, and is written also
// for no item at all.
func TestAListStepForEachItemWritesOneFileByTheItemsKey(t *testing.T) {
	work, src := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"instances.json":  `[{"id": "copy-1", "name": "yoink-copy-000000000001"}, {"id": "live-1", "name": "orders"}, {"id": "copy-2", "name": "yoink-copy-000000000002"}]`,
		"acl-copy-1.json": `[{"ip": "192.0.2.10/32"}]`, "acl-copy-2.json": `[{"ip": "0.0.0.0/0"}]`, "acl-live-1.json": `never read`,
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": filepath.Join(src, "instances.json")}, Stdout: "/work/instances.json"}, work, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	each := externalpoints.StepPlan{Exec: []string{tool(t), "acl", "list", "instance-id=$(each.copy.id)"}, Env: map[string]string{"LIST_TOOL": filepath.Join(src, "acl-$(each.copy.id).json")},
		Stdout: "/work/acls.json", ForEach: &externalpoints.ForEach{From: "instances.json", As: "copy", Key: "id", Where: &externalpoints.ItemMatch{Path: "name", Prefix: "yoink-copy-"}}}
	if err := externalpoints.RunStep(t.Context(), each, work, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	raw, _ := os.ReadFile(filepath.Join(work, "acls.json"))
	if err := json.Unmarshal(raw, &got); err != nil || len(got) != 2 || fmt.Sprint(got["copy-1"]) != "[map[ip:192.0.2.10/32]]" || fmt.Sprint(got["copy-2"]) != "[map[ip:0.0.0.0/0]]" {
		t.Fatalf("the file: %s, %v", raw, err)
	}
	// no copy listed: the file is an empty map
	work = t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "instances.json"), []byte(`[{"id": "live-1", "name": "orders"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := externalpoints.RunStep(t.Context(), each, work, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(work, "acls.json")); string(raw) != "{}" {
		t.Fatalf("the file for no item: %q", raw)
	}
	// a step for each item that writes a file names the key its items are kept by
	each.ForEach.Key = ""
	if err := externalpoints.RunStep(t.Context(), each, t.TempDir(), io.Discard, nil); err == nil {
		t.Fatal("a step for each item wrote a file without a key")
	}
}

// busyStep is a list step for each listed copy that reads it with a tool whose copy fails, while it is being deleted,
// as often as the item's fails says; a line that says so means SourceBusy.
func busyStep(t *testing.T, work string, failures ...failure.Declared) externalpoints.StepPlan {
	t.Helper()
	list := `[{"id": "copy-1", "fails": "0"}, {"id": "copy-2", "fails": "2"}]`
	if err := os.WriteFile(filepath.Join(work, "copies.json"), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	return externalpoints.StepPlan{Exec: []string{tool(t), "copy", "get", "$(each.copy.id)"}, Failures: failures, Stdout: "/work/states.json",
		Env:     map[string]string{"LIST_TOOL": "busy", "BUSY_ID": "$(each.copy.id)", "BUSY_FAILS": "$(each.copy.fails)", "BUSY_COUNT": filepath.Join(work, "count-$(each.copy.id)")},
		ForEach: &externalpoints.ForEach{From: "copies.json", As: "copy", Key: "id"}}
}

var sourceBusy = failure.Declared{Class: string(failure.SourceBusy), Pattern: `is in a transient state`}

// runs is how often a busy tool ran for an item.
func runs(t *testing.T, work, id string) int {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(work, "count-"+id))
	n, _ := strconv.Atoi(string(raw))
	return n
}

// A list step whose tool fails for an item with a line of a declared transient class, such as a copy being deleted,
// runs that item again after each pause, and passes when a later run succeeds.
func TestAListStepRunsAnItemAgainWhileItsSourceIsBusy(t *testing.T) {
	work := t.TempDir()
	var stderr bytes.Buffer
	waits := []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	if err := externalpoints.RunStep(t.Context(), busyStep(t, work, sourceBusy), work, &stderr, waits); err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	if runs(t, work, "copy-1") != 1 || runs(t, work, "copy-2") != 3 {
		t.Fatalf("runs: %d, %d", runs(t, work, "copy-1"), runs(t, work, "copy-2"))
	}
	raw, _ := os.ReadFile(filepath.Join(work, "states.json"))
	if string(raw) != `{"copy-1":{"id":"copy-1"},"copy-2":{"id":"copy-2"}}` {
		t.Fatalf("the file: %s", raw)
	}
	if strings.Count(stderr.String(), "the run for copy 2 (id=copy-2, fails=2) failed with SourceBusy") != 2 {
		t.Fatalf("the log does not say why the item ran again: %q", stderr.String())
	}
}

// A list step whose item stays busy after every pause fails with the declared class; a failure no declared transient
// class matches fails it at once, with its declared class or none.
func TestAListStepThatStaysBusyFailsWithItsDeclaredClass(t *testing.T) {
	waits := []time.Duration{time.Millisecond, time.Millisecond}
	for name, c := range map[string]struct {
		failures []failure.Declared
		fails    string
		class    failure.Class
		runs     int
	}{
		"busy after every pause":        {[]failure.Declared{sourceBusy}, "99", failure.SourceBusy, 3},
		"a class that is not transient": {[]failure.Declared{{Class: string(failure.PermissionDenied), Pattern: `transient state`}}, "99", failure.PermissionDenied, 1},
		"no declared failure":           {nil, "99", "", 1},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			plan := busyStep(t, work, c.failures...)
			if err := os.WriteFile(filepath.Join(work, "copies.json"), []byte(`[{"id": "copy-2", "fails": "`+c.fails+`"}]`), 0o600); err != nil {
				t.Fatal(err)
			}
			err := externalpoints.RunStep(t.Context(), plan, work, io.Discard, waits)
			if err == nil || failure.ClassOf(err) != c.class || !strings.Contains(err.Error(), "copy-2") || runs(t, work, "copy-2") != c.runs {
				t.Fatalf("%v (class %q), runs %d", err, failure.ClassOf(err), runs(t, work, "copy-2"))
			}
			if _, err := os.Stat(filepath.Join(work, "states.json")); err == nil {
				t.Fatal("a failed step left its file")
			}
		})
	}
	// a single run is tried again as an item is
	work := t.TempDir()
	plan := externalpoints.StepPlan{Exec: []string{tool(t)}, Failures: []failure.Declared{sourceBusy}, Stdout: "/work/state.json",
		Env: map[string]string{"LIST_TOOL": "busy", "BUSY_ID": "copy-3", "BUSY_FAILS": "1", "BUSY_COUNT": filepath.Join(work, "count-copy-3")}}
	if err := externalpoints.RunStep(t.Context(), plan, work, io.Discard, waits); err != nil || runs(t, work, "copy-3") != 2 {
		t.Fatalf("%v, runs %d", err, runs(t, work, "copy-3"))
	}
	// declared failures that do not hold start no tool
	plan.Failures = []failure.Declared{{Class: string(failure.ToolFailed), Pattern: "x"}}
	if err := externalpoints.RunStep(t.Context(), plan, t.TempDir(), io.Discard, waits); err == nil {
		t.Fatal("a step with an undeclarable class ran")
	}
}
