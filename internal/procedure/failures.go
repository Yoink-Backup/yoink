package procedure

import (
	"bytes"
	"regexp"

	"github.com/Yoink-Backup/yoink/internal/failure"
)

// maxLine is how much of one line of a tool's standard error the classifier looks at.
const maxLine = 4096

// classifier reads a tool's standard error line by line and keeps the class of the first line one of its action's
// declared failures matches, in their declared order. It keeps no line.
type classifier struct {
	patterns []*regexp.Regexp
	classes  []failure.Class
	line     []byte
	class    failure.Class
}

func newClassifier(failures []failure.Declared) (*classifier, error) {
	if err := failure.CheckDeclared(failures); err != nil {
		return nil, err
	}
	c := &classifier{}
	for _, f := range failures {
		c.patterns, c.classes = append(c.patterns, regexp.MustCompile(f.Pattern)), append(c.classes, failure.Class(f.Class))
	}
	return c, nil
}

// Write looks at every complete line; it never fails, so the tool never blocks on it.
func (c *classifier) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			c.line = append(c.line, p[:min(len(p), maxLine-len(c.line))]...)
			break
		}
		c.line = append(c.line, p[:min(i, maxLine-len(c.line))]...)
		c.match()
		p = p[i+1:]
	}
	return n, nil
}

func (c *classifier) match() {
	if c.class == "" {
		for i, re := range c.patterns {
			if re.Match(c.line) {
				c.class = c.classes[i]
				break
			}
		}
	}
	c.line = c.line[:0]
}

// failed classes a program's failure: the declared class its standard error showed, else ToolFailed.
func (c *classifier) failed(err error) error {
	if len(c.line) > 0 {
		c.match()
	}
	if c.class != "" {
		return failure.Classed(c.class, err)
	}
	return failure.Classed(failure.ToolFailed, err)
}
