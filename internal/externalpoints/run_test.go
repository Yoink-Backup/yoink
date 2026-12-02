package externalpoints_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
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
		if err := externalpoints.RunStep(t.Context(), plan, work, &stderr); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(work, name))
		if err != nil || string(got) != body {
			t.Fatalf("%s: %q, %v", name, got, err)
		}
		if !strings.Contains(stderr.String(), "a warning") {
			t.Fatalf("the tool's standard error is lost: %q", stderr.String())
		}
		if err := externalpoints.RunStep(t.Context(), plan, work, &stderr); err == nil {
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
	err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": "fail"}, Stdout: "/work/snapshots.json"}, work, &stderr)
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
		if err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Stdout: name}, work, &stderr); err == nil {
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
	if err := externalpoints.RunStep(t.Context(), externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": filepath.Join(src, "instances.json")}, Stdout: "/work/instances.json"}, work, io.Discard); err != nil {
		t.Fatal(err)
	}
	each := externalpoints.StepPlan{Exec: []string{tool(t), "acl", "list", "instance-id=$(each.copy.id)"}, Env: map[string]string{"LIST_TOOL": filepath.Join(src, "acl-$(each.copy.id).json")},
		Stdout: "/work/acls.json", ForEach: &externalpoints.ForEach{From: "instances.json", As: "copy", Key: "id", Where: &externalpoints.ItemMatch{Path: "name", Prefix: "yoink-copy-"}}}
	if err := externalpoints.RunStep(t.Context(), each, work, io.Discard); err != nil {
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
	if err := externalpoints.RunStep(t.Context(), each, work, io.Discard); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(work, "acls.json")); string(raw) != "{}" {
		t.Fatalf("the file for no item: %q", raw)
	}
	// a step for each item that writes a file names the key its items are kept by
	each.ForEach.Key = ""
	if err := externalpoints.RunStep(t.Context(), each, t.TempDir(), io.Discard); err == nil {
		t.Fatal("a step for each item wrote a file without a key")
	}
}
