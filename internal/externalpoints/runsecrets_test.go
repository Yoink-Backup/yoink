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

// runSecret is a run secret's value as the platform mints it.
var runSecret = externalpoints.NewRunSecret()

// A restore, verify or close step reads the run's secrets as $(run.<name>) in its environment, from the variable the
// platform gives its container; the tool never inherits that variable nor gets the value as an argument, and the
// step's program redacts the values from everything it writes: the tool's output and standard error and its own
// messages, also when the tool repeats its environment.
func TestARunSecretFillsTheStepAndNeverShowsInWhatItWrites(t *testing.T) {
	t.Setenv(externalpoints.RunSecretEnv("password"), runSecret)
	for _, action := range []string{externalpoints.ActionRestore, externalpoints.ActionVerify, externalpoints.ActionClose} {
		for _, fails := range []bool{false, true} {
			work := t.TempDir()
			record, called := calls(t)
			given := filepath.Join(t.TempDir(), "env")
			plan := externalpoints.ActionPlan{Action: action, Step: action + "-1", RunSecrets: []string{"password"}, CopyName: copyName, CopyID: "copy-1",
				StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "user", "set"}, Stdout: "/work/out.json",
					Env: map[string]string{"LIST_TOOL": "echo", "PW": "$(run.password)", "TOOL_ARGS": record, "TOOL_ENV": given}}}
			if fails {
				plan.Env["LIST_TOOL"] = "echo-fail"
			}
			if action == externalpoints.ActionClose {
				// a close step acts on the copy: an inspect showed it right before
				guard := inspectStep(t, "close-1", "close", inspected, "")
				guard.Copy, guard.CopyID = nil, "copy-1"
				if _, err := run(t, guard, work); err != nil {
					t.Fatal(err)
				}
			}
			var stdout, stderr bytes.Buffer
			err := externalpoints.RunAction(t.Context(), plan, work, &stdout, &stderr, time.Now)
			if c := called(); len(c) != 1 || c[0] != "user set" {
				t.Fatalf("%s: the tool's arguments: %q", action, c)
			}
			if got, _ := os.ReadFile(given); string(got) != runSecret {
				t.Fatalf("%s: the tool was not given the secret in its environment: %q", action, got)
			}
			written := stdout.String() + stderr.String()
			if err != nil {
				written += err.Error()
			}
			out, _ := os.ReadFile(filepath.Join(work, "out.json"))
			failed, _ := os.ReadFile(filepath.Join(work, ".yoink", "failed.json"))
			written += string(out) + string(failed)
			if strings.Contains(written, runSecret) || strings.Contains(written, runSecret[:16]) {
				t.Fatalf("%s: the secret shows in what the step wrote: %s", action, written)
			}
			if !strings.Contains(stderr.String()+string(failed), "[redacted]") && !fails {
				t.Fatalf("%s: the tool's words are lost: %q", action, stderr.String())
			}
			if !fails && (!strings.Contains(string(out), `"pw": "[redacted]"`) || !strings.Contains(string(out), `"inherited": ""`)) {
				t.Fatalf("%s: the output %s", action, out)
			}
		}
	}
}

// A run secret never reaches a tool's arguments, where the system's process list and a crash's dump show it: a plan
// that names one in an argument, as no coordinator writes it, never starts its tool, and its failure names the
// placeholder, not the value.
func TestARunSecretNeverReachesAToolsArguments(t *testing.T) {
	t.Setenv(externalpoints.RunSecretEnv("password"), runSecret)
	for _, action := range []string{externalpoints.ActionRestore, externalpoints.ActionVerify, externalpoints.ActionClose} {
		work := t.TempDir()
		record, called := calls(t)
		plan := externalpoints.ActionPlan{Action: action, Step: action + "-1", RunSecrets: []string{"password"}, CopyName: copyName, CopyID: "copy-1",
			StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "user", "set", "--password=$(run.password)"},
				Env: map[string]string{"LIST_TOOL": "echo", "PW": "$(run.password)", "TOOL_ARGS": record}}}
		if action == externalpoints.ActionClose {
			guard := inspectStep(t, "close-1", "close", inspected, "")
			guard.Copy, guard.CopyID = nil, "copy-1"
			if _, err := run(t, guard, work); err != nil {
				t.Fatal(err)
			}
		}
		stderr, err := run(t, plan, work)
		failed, _ := os.ReadFile(filepath.Join(work, ".yoink", "failed.json"))
		message := string(failed)
		if err != nil {
			message += err.Error()
		}
		if len(called()) != 0 || !strings.Contains(message, "$(run.password)") || strings.Contains(message+stderr, runSecret) {
			t.Fatalf("%s: calls %q, failure %q", action, called(), message)
		}
	}
}

// The redaction holds for a value split across the tool's writes.
func TestARedactedValueSplitAcrossWritesStaysRedacted(t *testing.T) {
	var out bytes.Buffer
	w := externalpoints.Redactor(&out, []string{runSecret})
	for _, part := range []string{"before ", runSecret[:5], runSecret[5:20], runSecret[20:] + " after", " " + runSecret} {
		if _, err := w.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(runSecret) != 32 || strings.Trim(runSecret, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.~") != "" {
		t.Fatalf("a run secret %q", runSecret)
	}
	if got := out.String(); got != "before [redacted] after [redacted]" {
		t.Fatalf("%q", got)
	}
}

// A release, inspect or list step never gets a run secret, and a step whose variable is missing never starts its tool.
func TestOnlyRestoreVerifyAndCloseStepsGetRunSecrets(t *testing.T) {
	for _, action := range []string{externalpoints.ActionRelease, externalpoints.ActionInspect} {
		t.Setenv(externalpoints.RunSecretEnv("password"), runSecret)
		record, called := calls(t)
		plan := externalpoints.ActionPlan{Action: action, Step: action + "-1", RunSecrets: []string{"password"}, CopyName: copyName, CopyID: "copy-1",
			StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "x"}, Env: map[string]string{"LIST_TOOL": "echo", "TOOL_ARGS": record, "PW": "$(run.password)"}}}
		if _, err := run(t, plan, t.TempDir()); err == nil || len(called()) != 0 {
			t.Fatalf("a %s step was given a run secret: %v, %q", action, err, called())
		}
	}
	record, called := calls(t)
	plan := externalpoints.ActionPlan{Action: externalpoints.ActionVerify, Step: "verify-1", RunSecrets: []string{"token"}, CopyName: copyName, CopyID: "copy-1",
		StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "x"}, Env: map[string]string{"LIST_TOOL": "echo", "TOOL_ARGS": record, "PW": "$(run.token)"}}}
	if _, err := run(t, plan, t.TempDir()); err == nil || !strings.Contains(err.Error(), "run.token") || len(called()) != 0 {
		t.Fatalf("a step without its secret's variable: %v, %q", err, called())
	}
}

// A run secret satisfies the usual rules for a password: 32 characters with a lowercase and an uppercase letter, a
// digit and a special character, all safe in arguments, the environment and URLs.
func TestEveryRunSecretHoldsEveryClassOfCharacter(t *testing.T) {
	const special = "-_.~"
	seen := map[string]bool{}
	for range 10000 {
		v := externalpoints.NewRunSecret()
		if len(v) != 32 || seen[v] {
			t.Fatalf("a run secret %q", v)
		}
		seen[v] = true
		var lower, upper, digit, other bool
		for _, r := range v {
			switch {
			case r >= 'a' && r <= 'z':
				lower = true
			case r >= 'A' && r <= 'Z':
				upper = true
			case r >= '0' && r <= '9':
				digit = true
			case strings.ContainsRune(special, r):
				other = true
			default:
				t.Fatalf("%q holds %q, which is not safe everywhere", v, r)
			}
		}
		if !lower || !upper || !digit || !other {
			t.Fatalf("%q lacks a class of characters", v)
		}
	}
}
