package web

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// pill is a state as the console shows it, everywhere: its word and its tone on the severity scale, drawn by the
// "status" template alone. Progress names what the state is of for the live region's announcement ("Backup"); Title
// says more on hover.
type pill struct {
	Tone, Word, Progress, Title string
}

// statusPill is a phase or state word as its pill: the word, with the tone statusTone gives it.
func statusPill(word string) pill { return pill{Tone: statusTone(word), Word: statusWord(word)} }

// tonedPill is a pill whose tone the caller decided, as a run's or a quota's state that depends on more than its word.
func tonedPill(tone, word string) pill { return pill{Tone: tone, Word: word} }

// progressOf marks a pill as the state of a record of a kind, which the live region announces when it changes.
func progressOf(kind string, p pill) pill { p.Progress = kind; return p }

// titled gives a pill a title, shown on hover.
func titled(title string, p pill) pill { p.Title = title; return p }

// statusTone is the tone a state word shows in its pill: ok for what worked, run for what is under way, warn for what
// needs a person, fail for what failed, and off for what waits, was stopped or says nothing either way.
func statusTone(word string) string {
	switch word {
	case api.Succeeded, api.RestoreVerified, "Ready", "Registered", "Passed", "Done", "Complete", "Retired", "Available", "Protected", "OK":
		return "ok"
	case api.Failed, api.RestoreAborted, "Incorrect", "Missing", "Parts missing", "Exceeded":
		return "fail"
	case api.Running, api.RunCaptured, api.RestoreRestoring, api.RestoreSwitching, api.RestoreRecording, "Released", "Prepared":
		return "run"
	case "RolledBack", "Rolled back", "Interrupted", "Overdue":
		return "warn"
	}
	return "off"
}

// statusWord is a state word as people read it: a recorded word in two parts ("RolledBack") gets its space back.
func statusWord(word string) string {
	switch word {
	case "":
		return "Not recorded"
	case "RolledBack":
		return "Rolled back"
	}
	return word
}

// conditionPill is a condition's status as its pill: True ok, False failed, Unknown off. It takes the status's own type,
// which a template cannot pass to a function of a plain string.
func conditionPill(status metav1.ConditionStatus) pill {
	tone := "off"
	switch status {
	case metav1.ConditionTrue:
		tone = "ok"
	case metav1.ConditionFalse:
		tone = "fail"
	}
	return pill{Tone: tone, Word: string(status)}
}
