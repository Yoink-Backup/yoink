// Package help is the program's help: every command's usage and description as data, which the commands' packages
// declare beside their code. The overview (`yoink help`), each command's help (`-h`), a usage error and the command
// reference (docs/reference/commands.md) are rendered from it.
package help

import (
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/terminal"
)

// Command is one command. Text between backticks in Detail is code.
type Command struct {
	// Name is what a person types after yoink, such as "backup" or "--offline restore"; its flag set has the same name.
	Name string
	// Args are the arguments in the order of the usage line, which wraps between them only.
	Args []string
	// Summary is one line, without a full stop.
	Summary string
	// Detail are the paragraphs below it.
	Detail []string
	// Examples are whole command lines.
	Examples []string
	// NoFlags marks a command without a flag set, whose help the frame prints (cmd/yoink).
	NoFlags bool
}

// Section is commands of one purpose.
type Section struct {
	Title    string
	Commands []Command
}

// Topic is a text about several commands, such as how they take their keys.
type Topic struct {
	Title string
	Text  []string
}

// Group is the commands of one situation, with a name for `yoink help <name>`.
type Group struct {
	Name, Title, Intro string
	Sections           []Section
	Topics             []Topic
}

var groups []Group

// Register declares a group of commands, so that Find knows them, and returns it.
func Register(g Group) Group {
	groups = append(groups, g)
	return g
}

// Commands are the group's commands in their order.
func (g Group) Commands() []Command {
	var out []Command
	for _, s := range g.Sections {
		out = append(out, s.Commands...)
	}
	return out
}

// Find is the registered command of a name.
func Find(name string) (Command, Group, bool) {
	for _, g := range groups {
		for _, c := range g.Commands() {
			if c.Name == name {
				return c, g, true
			}
		}
	}
	return Command{}, Group{}, false
}

// FindGroup is the registered group of a name.
func FindGroup(name string) (Group, bool) {
	i := slices.IndexFunc(groups, func(g Group) bool { return g.Name == name })
	if i < 0 {
		return Group{}, false
	}
	return groups[i], true
}

// Asked reports whether arg asks for help.
func Asked(arg string) bool { return arg == "-h" || arg == "--help" || arg == "-help" }

// Usage is the command's usage lines at most width columns wide, wrapped between arguments.
func (c Command) Usage(width int) []string {
	const hang = "    "
	line, used := "yoink "+c.Name, false
	var lines []string
	for _, a := range c.Args {
		if used && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(a) > width {
			lines, line = append(lines, line), hang+a
			continue
		}
		line, used = line+" "+a, true
	}
	return append(lines, line)
}

type page struct {
	strings.Builder
	style terminal.Style
}

func (p *page) heading(text string) { p.WriteString(p.style.Paint(terminal.Heading, text) + "\n") }

func (p *page) prose(indent int, text string) {
	for _, line := range terminal.Wrap(text, p.style.Prose()-indent) {
		p.WriteString(strings.Repeat(" ", indent) + p.code(line) + "\n")
	}
}

// code tones what stands between backticks. A wrapped line may end inside such a span, whose color then ends with it.
func (p *page) code(line string) string {
	parts := strings.Split(line, "`")
	if len(parts)%2 == 0 {
		return strings.ReplaceAll(line, "`", "")
	}
	for i := 1; i < len(parts); i += 2 {
		parts[i] = p.style.Paint(terminal.Command, parts[i])
	}
	return strings.Join(parts, "")
}

// rows writes terms with their descriptions beside them, or below a term that is wider than the column.
func (p *page) rows(column int, rows [][2]string) {
	for _, r := range rows {
		term, n := p.style.Paint(terminal.Command, r[0]), utf8.RuneCountInString(r[0])
		lines := terminal.Wrap(r[1], p.style.Prose()-column-4)
		p.WriteString("  " + term)
		if n > column {
			p.WriteString("\n")
			n = -2
		} else if len(lines) == 0 {
			p.WriteString("\n")
		}
		for _, line := range lines {
			p.WriteString(strings.Repeat(" ", column+2-n) + p.code(line) + "\n")
			n = -2
		}
	}
}

func (p *page) sections(sections []Section) {
	column := 0
	for _, s := range sections {
		for _, c := range s.Commands {
			column = max(column, utf8.RuneCountInString(c.Name))
		}
	}
	for _, s := range sections {
		p.WriteString("\n")
		p.heading(s.Title)
		rows := make([][2]string, len(s.Commands))
		for i, c := range s.Commands {
			rows[i] = [2]string{c.Name, c.Summary}
		}
		p.rows(column, rows)
	}
}

// Overview writes the program's help: what it is, how it is called, and a line per command of the groups shown; the
// groups in others are named with the command that lists them.
func Overview(w io.Writer, shown, others []Group) {
	p := page{style: terminal.For(w)}
	p.WriteString(p.style.Paint(terminal.Heading, "yoink") + " backs up, copies, tests and restores the data of a Kubernetes cluster\n\n")
	p.heading("Usage")
	p.WriteString("  yoink <command> [options]\n")
	var sections []Section
	for _, g := range shown {
		sections = append(sections, g.Sections...)
	}
	p.sections(sections)
	p.WriteString("\n")
	p.heading("More help")
	rows := [][2]string{{"yoink help <command>", "a command's arguments, options and examples"}}
	for _, g := range slices.Concat(shown, others) {
		if g.Name != "" {
			rows = append(rows, [2]string{"yoink help " + g.Name, g.Intro})
		}
	}
	column := 0
	for _, r := range rows {
		column = max(column, len(r[0]))
	}
	p.rows(column, rows)
	fmt.Fprint(w, p.String())
}

// PrintGroup writes a group's commands and topics.
func PrintGroup(w io.Writer, g Group) {
	p := page{style: terminal.For(w)}
	p.heading(g.Title)
	p.prose(2, g.Intro)
	p.sections(g.Sections)
	for _, t := range g.Topics {
		p.WriteString("\n")
		p.heading(t.Title)
		p.paragraphs(t.Text)
	}
	p.WriteString("\nRun " + p.style.Paint(terminal.Command, "yoink help <command>") + " for a command's arguments and options.\n")
	fmt.Fprint(w, p.String())
}

func (p *page) paragraphs(text []string) {
	for i, paragraph := range text {
		if i > 0 {
			p.WriteString("\n")
		}
		p.prose(2, paragraph)
	}
}

// Print writes a command's help with its flag set's options.
func Print(w io.Writer, fs *flag.FlagSet) {
	c, g, ok := Find(fs.Name())
	if !ok {
		c = Command{Name: fs.Name(), Args: []string{"[options]"}}
	}
	PrintCommand(w, c, g, fs)
}

// PrintCommand writes the help of a command of a group; fs is nil for a command without options.
func PrintCommand(w io.Writer, c Command, g Group, fs *flag.FlagSet) {
	p := page{style: terminal.For(w)}
	if c.Summary != "" {
		p.prose(0, c.Summary)
		p.WriteString("\n")
	}
	p.heading("Usage")
	for _, line := range c.Usage(p.style.Prose() - 2) {
		p.WriteString("  " + line + "\n")
	}
	if len(c.Detail) > 0 {
		p.WriteString("\n")
		p.heading("Description")
		p.paragraphs(c.Detail)
	}
	if fs != nil {
		p.options(fs)
	}
	if len(c.Examples) > 0 {
		p.WriteString("\n")
		p.heading("Examples")
		for _, e := range c.Examples {
			p.WriteString("  " + p.style.Paint(terminal.Command, e) + "\n")
		}
	}
	if len(g.Topics) > 0 {
		p.WriteString("\n")
		p.heading("See also")
		titles := make([]string, len(g.Topics))
		for i, t := range g.Topics {
			titles[i] = strings.ToLower(t.Title)
		}
		p.prose(2, "`yoink help "+g.Name+"`: "+strings.Join(titles, ", "))
	}
	fmt.Fprint(w, p.String())
}

// placeholders are the names of the flag package's value kinds in the options' list.
var placeholders = map[string]string{"string": "text", "int": "number", "uint": "number", "float": "number"}

func (p *page) options(fs *flag.FlagSet) {
	var rows [][2]string
	fs.VisitAll(func(f *flag.Flag) {
		kind, usage := flag.UnquoteUsage(f)
		name := "--" + f.Name
		if kind != "" {
			if better, ok := placeholders[kind]; ok {
				kind = better
			}
			name += " <" + kind + ">"
		}
		switch f.DefValue {
		case "", "0", "0s", "false", "[]":
		default:
			usage += " (default: " + f.DefValue + ")"
		}
		rows = append(rows, [2]string{name, usage})
	})
	if len(rows) == 0 {
		return
	}
	p.WriteString("\n")
	p.heading("Options")
	const widest = 26
	column := 0
	for _, r := range rows {
		if n := utf8.RuneCountInString(r[0]); n <= widest {
			column = max(column, n)
		}
	}
	p.rows(column, rows)
}

// Misuse writes what is wrong with a command line, the command's usage and where its options are described.
func Misuse(w io.Writer, name string, problem error) {
	s := terminal.For(w)
	terminal.Fail(w, problem)
	c, _, ok := Find(name)
	if !ok {
		return
	}
	fmt.Fprintln(w)
	for i, line := range c.Usage(s.Prose() - len("usage: ")) {
		prefix := "usage: "
		if i > 0 {
			prefix = "       "
		}
		fmt.Fprintln(w, prefix+line)
	}
	fmt.Fprintln(w, "Run "+s.Paint(terminal.Command, "yoink help "+name)+" for the details.")
}

// Markdown is a group as a part of the command reference: a section of the page with a heading per command.
func (g Group) Markdown() string {
	var b strings.Builder
	b.WriteString("\n## " + g.Title + "\n\n" + g.Intro + "\n")
	for _, c := range g.Commands() {
		b.WriteString("\n### yoink " + c.Name + "\n\n```text\n" + strings.Join(c.Usage(100), "\n") + "\n```\n\n")
		for i, paragraph := range append([]string{c.Summary + "."}, c.Detail...) {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(strings.Join(terminal.Wrap(paragraph, 118), "\n") + "\n")
		}
	}
	for _, t := range g.Topics {
		b.WriteString("\n### " + t.Title + "\n")
		for _, paragraph := range t.Text {
			b.WriteString("\n" + strings.Join(terminal.Wrap(paragraph, 118), "\n") + "\n")
		}
	}
	return b.String()
}
