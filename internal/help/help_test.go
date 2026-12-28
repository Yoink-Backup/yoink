package help

import (
	"bytes"
	"errors"
	"flag"
	"strings"
	"testing"
	"unicode/utf8"
)

var testGroup = Register(Group{Name: "testing", Title: "Testing", Intro: "for tests", Sections: []Section{{Title: "Try", Commands: []Command{{
	Name: "try", Args: []string{"<namespace>/<data set>", "--cluster <cluster>", "[--reason <why>]"}, Summary: "Try a data set",
	Detail: []string{"It reads `--cluster` first."},
}}}}, Topics: []Topic{{Title: "Keys", Text: []string{"From the environment."}}}})

func TestPrintShowsUsageDescriptionAndOptions(t *testing.T) {
	fs := flag.NewFlagSet("try", flag.ContinueOnError)
	fs.String("cluster", "", "the cluster")
	fs.Bool("a-switch-with-quite-a-long-name", false, "on")
	fs.Int("workers", 4, strings.Repeat("many words ", 20))
	var b bytes.Buffer
	Print(&b, fs)
	for _, want := range []string{
		"Try a data set\n\nUsage\n  yoink try <namespace>/<data set> --cluster <cluster> [--reason <why>]\n",
		"\nDescription\n  It reads --cluster first.\n",
		"\n  --a-switch-with-quite-a-long-name\n                      on\n",
		"\n  --cluster <text>    the cluster\n", "(default: 4)", "yoink help testing: keys",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, &b)
		}
	}
	for line := range strings.Lines(b.String()) {
		if n := utf8.RuneCountInString(line); n > 101 {
			t.Errorf("%d columns: %q", n, line)
		}
	}
}

func TestUsageWrapsBetweenArguments(t *testing.T) {
	got := strings.Join(testGroup.Commands()[0].Usage(40), "\n")
	if want := "yoink try <namespace>/<data set>\n    --cluster <cluster> [--reason <why>]"; got != want {
		t.Errorf("got %q", got)
	}
}

func TestMisuseNamesTheProblemFirstAndTheHelpLast(t *testing.T) {
	var b bytes.Buffer
	Misuse(&b, "try", errors.New("name a cluster"))
	want := "yoink: name a cluster\n\nusage: yoink try <namespace>/<data set> --cluster <cluster> [--reason <why>]\nRun yoink help try for the details.\n"
	if b.String() != want {
		t.Errorf("got %q", b.String())
	}
}
