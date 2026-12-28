package terminal

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Cell is one value of a table and what it means.
type Cell struct {
	Text string
	Tone Tone
}

// Cells are plain values.
func Cells(values ...string) []Cell {
	out := make([]Cell, len(values))
	for i, v := range values {
		out[i] = Cell{Text: v}
	}
	return out
}

// Table is a table of values, one row per line.
type Table struct {
	Header []string
	Rows   [][]Cell
}

// Add appends a row.
func (t *Table) Add(row ...Cell) { t.Rows = append(t.Rows, row) }

// Write writes the table in the style of w.
func (t *Table) Write(w io.Writer) error {
	_, err := io.WriteString(w, t.Render(For(w)))
	return err
}

// Render is the table in a style: aligned columns, or, on a terminal too narrow for them, one block of named values per
// row.
func (t *Table) Render(s Style) string {
	const gap = 2
	widths := make([]int, len(t.Header))
	for i, h := range t.Header {
		widths[i] = utf8.RuneCountInString(h)
	}
	rows := make([][]Cell, len(t.Rows))
	for r, row := range t.Rows {
		rows[r] = make([]Cell, len(row))
		for i, c := range row {
			c.Text = Clean(c.Text)
			if c.Text == "" {
				c = Cell{Text: "-", Tone: Dim}
			}
			rows[r][i] = c
			widths[i] = max(widths[i], utf8.RuneCountInString(c.Text))
		}
	}
	total := gap * (len(widths) - 1)
	label := 0
	for i, n := range widths {
		total += n
		label = max(label, utf8.RuneCountInString(t.Header[i]))
	}
	var b strings.Builder
	if s.Width > 0 && total > s.Width {
		for r, row := range rows {
			if r > 0 {
				b.WriteString("\n")
			}
			for i, c := range row {
				fmt.Fprintf(&b, "%s  %s\n", s.Paint(Heading, pad(t.Header[i], label)), s.Paint(c.Tone, c.Text))
			}
		}
		return b.String()
	}
	line := func(row []Cell) {
		for i, c := range row {
			text := s.Paint(c.Tone, c.Text)
			if i < len(row)-1 {
				text += strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.Text)+gap)
			}
			b.WriteString(text)
		}
		b.WriteString("\n")
	}
	header := Cells(t.Header...)
	for i := range header {
		header[i].Tone = Heading
	}
	line(header)
	for _, row := range rows {
		line(row)
	}
	return b.String()
}

// Fields writes named values below a line, the names aligned.
func Fields(w io.Writer, fields ...[2]string) {
	s := For(w)
	width := 0
	for _, f := range fields {
		width = max(width, utf8.RuneCountInString(f[0]))
	}
	for _, f := range fields {
		fmt.Fprintf(w, "  %s  %s\n", s.Paint(Dim, pad(f[0], width)), f[1])
	}
}

func pad(text string, width int) string {
	return text + strings.Repeat(" ", max(width-utf8.RuneCountInString(text), 0))
}
