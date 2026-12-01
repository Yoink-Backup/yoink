package web

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The console's severity scale: the five tone classes are the only place a colour gets a meaning. ok is green (it
// worked), run blue (it runs), warn amber (it needs a person), fail red (it failed) and off grey (nothing to say).
// Every component takes its colour from the scale's --c and --soft, so a text is coloured only when its element
// carries a tone.
var scale = []string{".ok", ".run", ".warn", ".fail", ".off"}

// neutral are the classes of explanations, hints and gaps: plain information, which never carries a tone.
var neutral = []string{"why", "note", "hint", "gap", "gap-inline", "reason", "empty-state", "muted", "sub", "legend"}

var (
	cssComment = regexp.MustCompile(`(?s)/\*.*?\*/`)
	cssRule    = regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`)
	toneColour = regexp.MustCompile(`var\(--(ok|run|warn|fail|gold)(-soft)?\b`)
	classAttr  = regexp.MustCompile(`class="([^"]*)"`)
)

func asset(t *testing.T, name string) string {
	t.Helper()
	b, err := assets.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOnlyTheSeverityScaleGivesAColourAMeaning(t *testing.T) {
	css := cssComment.ReplaceAllString(asset(t, "status.css"), "")
	defined := map[string]bool{}
	for _, rule := range cssRule.FindAllStringSubmatch(css, -1) {
		selector, body := strings.TrimSpace(rule[1]), rule[2]
		if slices.Contains(scale, selector) {
			defined[selector] = true
			continue
		}
		if toneColour.MatchString(body) {
			t.Errorf("%s names a severity colour of its own; give its element a tone class and use var(--c) or var(--soft)", selector)
		}
		// an explanation takes no tone: neither set on it nor read from an ancestor's
		for _, part := range strings.Split(selector, ",") {
			words := strings.FieldsFunc(part, func(r rune) bool { return r == ' ' || r == '>' || r == '+' || r == '~' })
			if len(words) == 0 {
				continue
			}
			last := words[len(words)-1]
			for _, class := range neutral {
				if (last == "."+class || strings.HasPrefix(last, "."+class+":")) && (strings.Contains(body, "var(--c)") || strings.Contains(body, "var(--soft)") || strings.Contains(body, "--c:")) {
					t.Errorf("%s is an explanation and takes a severity colour", part)
				}
			}
		}
	}
	for _, tone := range scale {
		if !defined[tone] {
			t.Errorf("the scale has no rule %s", tone)
		}
	}
}

func TestExplanationsCarryNoTone(t *testing.T) {
	tones := []string{"ok", "run", "warn", "fail", "tone-text"}
	for _, name := range []string{"status.html", "points.html", "fleet.html", "navigation.html", "runs.html", "records.html", "dataset.html", "switchovers.html"} {
		page := asset(t, name)
		if strings.Contains(page, "style=") {
			t.Errorf("%s styles an element inline; colours come from the stylesheet's scale", name)
		}
		for _, attr := range classAttr.FindAllStringSubmatch(page, -1) {
			classes := strings.Fields(attr[1])
			if !slices.ContainsFunc(classes, func(c string) bool { return slices.Contains(neutral, c) }) {
				continue
			}
			for _, c := range classes {
				// a tone, or a template action that could become one when the page renders
				if slices.Contains(tones, c) || strings.Contains(c, "{{") || strings.Contains(c, "}}") {
					t.Errorf("%s: class=%q marks an explanation and gives it a tone (%s)", name, attr[1], c)
				}
			}
		}
	}
}

// TestEveryToneIsOnTheScale: the tones the pages compute are the scale's.
func TestEveryToneIsOnTheScale(t *testing.T) {
	for _, phase := range []string{"", "Succeeded", "Failed", "Running", "Pending", "Verified", "Aborted", "Registered", "Incorrect", "anything"} {
		if tone := statusTone(phase); !slices.Contains(scale, "."+tone) {
			t.Errorf("phase %q has the tone %q, which is not on the scale", phase, tone)
		}
	}
}
