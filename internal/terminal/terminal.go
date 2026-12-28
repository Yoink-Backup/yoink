// Package terminal writes the program's output for people: colors, wrapped prose and tables. What a writer gets depends
// on what it is. A terminal gets colors (unless NO_COLOR is set or TERM is dumb) and lines that fit its width; a pipe or
// a file gets the same words without either, so that a script reads plain text.
package terminal

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

// Tone is what a piece of text means, which a terminal shows as a color. The words say the same without it.
type Tone string

// The tones, each as its SGR parameters.
const (
	Plain   Tone = ""
	Heading Tone = "1"
	Command Tone = "36"
	Dim     Tone = "2"
	Good    Tone = "32"
	Caution Tone = "33"
	Bad     Tone = "1;31"
)

const (
	// plainWidth is where help wraps when no terminal says its width.
	plainWidth = 100
	// maxWidth keeps the lines of prose readable on a wide terminal, minWidth keeps a layout on a narrow one.
	maxWidth = 110
	minWidth = 40
)

// Style is how one writer is written to.
type Style struct {
	// Color says that tones become colors.
	Color bool
	// Width is the terminal's width in columns, 0 for a writer that is no terminal.
	Width int
}

// For is the style of w.
func For(w io.Writer) Style {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return Style{}
	}
	s := Style{Width: plainWidth}
	if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
		s.Width = width
	}
	s.Color = os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && enableColor(f)
	return s
}

// Interactive reports whether w is a terminal, so that a person reads what is written.
func Interactive(w io.Writer) bool { return For(w).Width > 0 }

// Paint gives text its tone.
func (s Style) Paint(tone Tone, text string) string {
	if !s.Color || tone == Plain || text == "" {
		return text
	}
	return "\x1b[" + string(tone) + "m" + text + "\x1b[0m"
}

// Prose is the width that prose wraps at.
func (s Style) Prose() int {
	if s.Width == 0 {
		return plainWidth
	}
	return min(max(s.Width, minWidth), maxWidth)
}

// Wrap breaks text into lines of at most width columns, between words only: a longer word keeps its own line whole.
func Wrap(text string, width int) []string {
	var lines []string
	line, used := "", 0
	for _, word := range strings.Fields(text) {
		n := utf8.RuneCountInString(word)
		if used > 0 && used+1+n > width {
			lines = append(lines, line)
			line, used = "", 0
		}
		if used > 0 {
			line, used = line+" ", used+1
		}
		line, used = line+word, used+n
	}
	if used > 0 {
		lines = append(lines, line)
	}
	return lines
}

// Prose writes text, whose lines are paragraphs, wrapped to a terminal's width with each line's own indentation; any
// other writer gets it as it is.
func Prose(w io.Writer, tone Tone, text string) {
	s := For(w)
	if s.Width == 0 {
		fmt.Fprint(w, text)
		return
	}
	for paragraph := range strings.Lines(text) {
		body := strings.TrimLeft(paragraph, " ")
		indent := paragraph[:len(paragraph)-len(body)]
		for _, line := range Wrap(body, s.Prose()-len(indent)) {
			fmt.Fprintln(w, indent+s.Paint(tone, line))
		}
	}
}

// Fail writes why the program, or a command of it, failed. Every further line of a longer error is indented below it.
func Fail(w io.Writer, err error) {
	s := For(w)
	fmt.Fprintln(w, s.Paint(Bad, "yoink:")+" "+strings.ReplaceAll(strings.TrimRight(err.Error(), "\n"), "\n", "\n  "))
}

// Warn writes a warning: the command goes on.
func Warn(w io.Writer, format string, args ...any) {
	fmt.Fprintln(w, For(w).Paint(Caution, "warning:")+" "+fmt.Sprintf(format, args...))
}

// Done writes what a command did, its first words toned as a success.
func Done(w io.Writer, what, format string, args ...any) {
	fmt.Fprintln(w, For(w).Paint(Good, what)+fmt.Sprintf(format, args...))
}

// Next writes a command the person may run now below what it is for, on a line of its own to copy it from.
func Next(w io.Writer, what, command string) {
	fmt.Fprintf(w, "  %s\n    %s\n", what, For(w).Paint(Command, command))
}

// JSON is an encoder to w: indented for a person at a terminal, one line per value for a program.
func JSON(w io.Writer) *json.Encoder {
	e := json.NewEncoder(w)
	if Interactive(w) {
		e.SetIndent("", "  ")
	}
	return e
}

// Clean replaces the control characters of a value that others wrote, so that none moves the terminal or forges a line.
func Clean(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return ' '
		}
		return r
	}, text)
}

// Duration is a duration in its two largest units, such as 2d3h or 45m; less than a minute is "<1m".
func Duration(d time.Duration) string {
	if d < 0 {
		return "-" + Duration(-d)
	}
	d = d.Round(time.Minute)
	days, hours, minutes := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour), int(d%time.Hour/time.Minute)
	pair := func(a int, unit string, b int, sub string) string {
		if b == 0 {
			return fmt.Sprintf("%d%s", a, unit)
		}
		return fmt.Sprintf("%d%s%d%s", a, unit, b, sub)
	}
	switch {
	case days > 0:
		return pair(days, "d", hours, "h")
	case hours > 0:
		return pair(hours, "h", minutes, "m")
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	}
	return "<1m"
}
