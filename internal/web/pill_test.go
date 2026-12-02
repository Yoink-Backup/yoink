package web

import (
	"bytes"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// Every state the console shows takes its tone from its meaning: a failure is red, what runs blue, what worked green,
// what needs a person amber, and what waits, was stopped or says nothing grey.
func TestAStateWordsToneIsItsMeaning(t *testing.T) {
	for tone, words := range map[string][]string{
		"ok":   {"Succeeded", "Passed", "Verified", "Done", "Complete", "Retired", "Registered", "Ready", "Available", "Protected"},
		"fail": {"Failed", "Aborted", "Incorrect", "Missing", "Parts missing", "Exceeded"},
		"run":  {"Running", "Captured", "Restoring", "Switching", "Recording", "Released", "Prepared"},
		"warn": {"RolledBack", "Rolled back", "Interrupted", "Overdue"},
		"off":  {"Pending", "Waiting", "Stopped", "Undone", "Not checked", "Not run", "", "Something new"},
	} {
		for _, word := range words {
			if got := statusTone(word); got != tone {
				t.Errorf("%q shows the tone %s, not %s", word, got, tone)
			}
		}
	}
}

// The pill is one component: the status template draws it, and it alone, so that no state can show as plain text in
// one place and as a pill in another. (The person menu builds the same markup for its rights list, which arrive as JSON.)
func TestOnlyTheStatusTemplateDrawsAPill(t *testing.T) {
	define := regexp.MustCompile(`(?s)\{\{define "status"\}\}.*?\{\{end\}\}`)
	names, err := fs.Glob(assets, "*.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		text := define.ReplaceAllString(asset(t, name), "")
		if strings.Contains(text, `class="badge`) {
			t.Errorf("%s draws a pill of its own; use {{template \"status\" (status .Phase)}} or (pill .Tone .Word)", name)
		}
	}
}

func TestThePillCarriesItsToneWordAndAnnouncement(t *testing.T) {
	var out bytes.Buffer
	if err := pages(place{}).ExecuteTemplate(&out, "status", progressOf("Backup", titled("since 2 Dec", statusPill("Failed")))); err != nil {
		t.Fatal(err)
	}
	if want := `<span class="badge fail" data-progress="Backup" title="since 2 Dec">Failed</span>`; out.String() != want {
		t.Errorf("the pill is %s, not %s", out.String(), want)
	}
	out.Reset()
	if err := pages(place{}).ExecuteTemplate(&out, "status", statusPill("RolledBack")); err != nil {
		t.Fatal(err)
	}
	if want := `<span class="badge warn">Rolled back</span>`; out.String() != want {
		t.Errorf("the pill is %s, not %s", out.String(), want)
	}
}
