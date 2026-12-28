package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/cli"
	"github.com/Yoink-Backup/yoink/internal/help"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/serve"
)

// commandsPage is the command reference, docs/reference/commands.md.
var commandsPage = filepath.Join("..", "..", "docs", "reference", "commands.md")

// commandGroups are the command reference's sections.
func commandGroups() []help.Group {
	return []help.Group{cli.Help, offline.Help, serve.Help, programHelp}
}

// commandReference renders the command reference from the program's own help, group by group.
func commandReference() string {
	var b strings.Builder
	b.WriteString(`# Commands

## Overview

This page lists every command of ` + "`yoink`" + ` with its arguments, from the same source as ` + "`yoink help`" + `; run ` + "`yoink help <command>`" + `
for a command's options. Exit codes: 0 done (a warning included), 1 a step failed, 2 usage error; [` + "`yoink report`" + `](report.md) adds
3 and 4 for its verdict. What the commands do is explained in the how-to guides: [the guides' index](../operations.md) for the commands against a cluster,
[restore without the cluster](../how-to/restore-without-the-cluster.md) for the offline ones, and the other reference
pages for the platform's own.

A terminal gets colors, unless ` + "`NO_COLOR`" + ` is set or ` + "`TERM`" + ` is ` + "`dumb`" + `; a pipe or a file gets plain text.

<!-- Generated from the program's help by cmd/yoink/commands_test.go: YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink -->
`)
	for _, g := range commandGroups() {
		b.WriteString(g.Markdown())
	}
	return b.String()
}

// TestTheCommandReferenceIsTheHelp: the command reference holds every command as the program's help describes it,
// so a changed command fails here until the page says the same. YOINK_UPDATE_COMMANDS=1 rewrites the page.
func TestTheCommandReferenceIsTheHelp(t *testing.T) {
	want := commandReference()
	if os.Getenv("YOINK_UPDATE_COMMANDS") == "1" {
		if err := os.WriteFile(commandsPage, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(commandsPage)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("%s is not the program's help: run YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink", commandsPage)
	}
	if !strings.Contains(want, "\n### yoink crds\n") {
		t.Error("the page lacks yoink crds")
	}
}

// Every documented command answers `yoink help <command>` and its own -h on standard output, with its usage first and
// within 100 columns, and an undocumented one is not run by asking for its help.
func TestEveryCommandAnswersItsHelp(t *testing.T) {
	for _, g := range commandGroups() {
		for _, c := range g.Commands() {
			for _, args := range [][]string{append([]string{"help"}, strings.Fields(c.Name)...), append(strings.Fields(c.Name), "-h")} {
				if c.Name == "engine-exec" && args[0] != "help" || c.Name == "engine-isolated" && args[0] != "help" {
					continue // main hands these over before anything else of the program runs
				}
				out, code := captureStdout(t, func(w *os.File) int { return run(t.Context(), args, w, w) })
				if code != 0 || !strings.HasPrefix(out, c.Summary) || !strings.Contains(out, "\nUsage\n  yoink "+c.Name) {
					t.Errorf("%v: exit %d, %.300q", args, code, out)
				}
				for line := range strings.Lines(out) {
					if words := strings.Fields(line); utf8.RuneCountInString(line) > 101 && len(words) > 2 && !strings.Contains(out, "Examples") {
						t.Errorf("%v: %d columns: %s", args, utf8.RuneCountInString(line), line)
					}
				}
			}
		}
	}
	for _, name := range []string{"list-step", "nonsense"} {
		if code, _, errs := execute(t, "0.1.0", "help", name); code != exitUsage || !strings.Contains(errs, "unknown command") {
			t.Errorf("help %s: exit %d, %s", name, code, errs)
		}
	}
}

// captureStdout runs f with a file as the process's standard output, which the in-cluster commands write their help to.
func captureStdout(t *testing.T, f func(*os.File) int) (string, int) {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	previous := os.Stdout
	os.Stdout = file
	defer func() { os.Stdout = previous }()
	code := f(file)
	out, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

// Every command a chart runs and a person may read about is in the help; the steps' internal ones are named here.
func TestTheHelpNamesEveryInClusterCommand(t *testing.T) {
	internal := []string{"list-step", "list-report", "external-step", "external-report", "external-hold", "external-access-report"}
	for _, name := range serve.Commands {
		if _, _, ok := help.Find(name); ok == slices.Contains(internal, name) {
			t.Errorf("%s: in the help %v", name, ok)
		}
	}
}

// The overview fits a screen and names what it leaves out.
func TestTheOverviewIsShortAndPlainInAPipe(t *testing.T) {
	code, out, errs := execute(t, "0.1.0", "help")
	if code != 0 || errs != "" || strings.Contains(out, "\x1b") || strings.Count(out, "\n") > 60 {
		t.Errorf("exit %d, %d lines, stderr %q", code, strings.Count(out, "\n"), errs)
	}
	for _, want := range []string{"\n  backup ", "\n  --offline restore ", "yoink help in-cluster", "yoink help offline"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if code, bare, errs := execute(t, "0.1.0"); code != exitUsage || bare != "" || errs != out {
		t.Errorf("without a command: exit %d, stdout %q", code, bare)
	}
}
