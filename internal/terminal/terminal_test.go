package terminal

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// A pipe gets the words alone: no color sequence reaches a script or a log.
func TestAWriterThatIsNoTerminalGetsPlainText(t *testing.T) {
	var b bytes.Buffer
	Fail(&b, errors.New("one\ntwo"))
	Warn(&b, "low on %s", "space")
	Done(&b, "Started", " it")
	Next(&b, "Stop it:", "yoink stop a/b")
	Prose(&b, Heading, strings.Repeat("word ", 60)+"\n")
	table := Table{Header: []string{"NAME", "STATE"}}
	table.Add(Cell{Text: "a"}, Cell{"Failed", Bad})
	if err := table.Write(&b); err != nil {
		t.Fatal(err)
	}
	want := "yoink: one\n  two\nwarning: low on space\nStarted it\n  Stop it:\n    yoink stop a/b\n" +
		strings.Repeat("word ", 60) + "\nNAME  STATE\na     Failed\n"
	if b.String() != want {
		t.Errorf("got  %q\nwant %q", b.String(), want)
	}
}

func TestATableAlignsItsColumnsAroundTheirColors(t *testing.T) {
	table := Table{Header: []string{"NAME", "STATE", "TIER"}}
	table.Add(Cell{Text: "orders"}, Cell{"Failed", Bad}, Cell{Text: "t2"})
	table.Add(Cell{Text: "é"}, Cell{"Registered", Good}, Cell{})
	got := table.Render(Style{Color: true, Width: 80})
	want := "\x1b[1mNAME\x1b[0m    \x1b[1mSTATE\x1b[0m       \x1b[1mTIER\x1b[0m\n" +
		"orders  \x1b[1;31mFailed\x1b[0m      t2\n" +
		"é       \x1b[32mRegistered\x1b[0m  \x1b[2m-\x1b[0m\n"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestATableTooWideForTheTerminalNamesEachValue(t *testing.T) {
	table := Table{Header: []string{"NAME", "BUCKET"}}
	table.Add(Cells("orders", strings.Repeat("b", 40))...)
	table.Add(Cells("carts", "c")...)
	want := "NAME    orders\nBUCKET  " + strings.Repeat("b", 40) + "\n\nNAME    carts\nBUCKET  c\n"
	if got := table.Render(Style{Width: 40}); got != want {
		t.Errorf("got %q", got)
	}
	if got := table.Render(Style{}); !strings.HasPrefix(got, "NAME    BUCKET\n") {
		t.Errorf("a pipe got %q", got)
	}
}

// A value of the cluster or a bucket neither moves the terminal nor forges a row.
func TestATableNeutralizesControlCharacters(t *testing.T) {
	table := Table{Header: []string{"REASON"}}
	table.Add(Cell{Text: "a\x1b[2Jb\nc\u202ed"})
	if got := table.Render(Style{Color: true, Width: 80}); strings.Contains(got, "\x1b[2J") || strings.Count(got, "\n") != 2 || strings.Contains(got, "\u202e") {
		t.Errorf("got %q", got)
	}
}

func TestWrapBreaksBetweenWordsOnly(t *testing.T) {
	got := Wrap("a  bb ccc yoink--offline--restore d", 8)
	if strings.Join(got, "|") != "a bb ccc|yoink--offline--restore|d" {
		t.Errorf("got %q", got)
	}
}

func TestDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		20 * time.Second: "<1m", 45 * time.Minute: "45m", 3 * time.Hour: "3h", 51*time.Hour + 23*time.Minute: "2d3h",
		90 * time.Minute: "1h30m", -time.Hour: "-1h",
	} {
		if got := Duration(d); got != want {
			t.Errorf("%s: %q, want %q", d, got, want)
		}
	}
}
