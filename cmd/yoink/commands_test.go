package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/cli"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/serve"
)

// commandsPage is the command reference, docs/reference/commands.md.
var commandsPage = filepath.Join("..", "..", "docs", "reference", "commands.md")

// commandReference renders the command reference from the program's own usage text, group by group, so the page says
// what `yoink help` prints.
func commandReference() string {
	var b strings.Builder
	b.WriteString(`# Commands

## Overview

This page lists every command of ` + "`yoink`" + ` with its arguments, as ` + "`yoink help`" + ` prints them; run a command with ` + "`-h`" + `
for its options. Exit codes: 0 done (a warning included), 1 a step failed, 2 usage error; [` + "`yoink report`" + `](report.md) adds
3 and 4 for its verdict. What the commands do is explained in the how-to guides: [the guides' index](../operations.md) for the commands against a cluster,
[restore without the cluster](../how-to/restore-without-the-cluster.md) for the offline ones, and the other reference
pages for the platform's own.

<!-- Generated from the program's usage text by cmd/yoink/commands_test.go: YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink -->
`)
	for _, group := range []struct{ title, intro, usage string }{
		{"Against a cluster", "With your kubeconfig and your sign-in:", cli.Usage},
		{"Offline", "With nothing but the backups' buckets, a provider key and the escrowed key (`yoink --offline <command>`):", offline.Usage},
		{"In a cluster", "The platform's own components, which the chart runs:", serve.Usage},
		{"The program itself", "", programUsage},
	} {
		b.WriteString("\n## " + group.title + "\n\n")
		if group.intro != "" {
			b.WriteString(group.intro + "\n\n")
		}
		b.WriteString("```text\n" + strings.Trim(group.usage, "\n") + "\n```\n")
	}
	return b.String()
}

// TestTheCommandReferenceIsTheHelp: the command reference holds every group of the usage text as the program prints it,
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
		t.Fatalf("%s is not the program's usage: run YOINK_UPDATE_COMMANDS=1 go test -run TestTheCommandReferenceIsTheHelp ./cmd/yoink", commandsPage)
	}
	for _, part := range []string{cli.Usage, offline.Usage, serve.Usage, programUsage} {
		if !strings.Contains(usage, part) {
			t.Errorf("the usage text lacks a group the page lists: %.60q", part)
		}
	}
	if !strings.Contains(want, "\n  crds ") {
		t.Error("the page lacks yoink crds")
	}
}
