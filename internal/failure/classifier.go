package failure

import (
	"bytes"
	"regexp"
)

// maxLine is how much of one line of a tool's standard error the classifier looks at.
const maxLine = 4096

// Classifier reads a tool's standard error line by line and keeps the class of the first line one of its action's
// declared failures matches, in their declared order. It keeps no line.
type Classifier struct {
	patterns []*regexp.Regexp
	classes  []Class
	line     []byte
	class    Class
}

func NewClassifier(failures []Declared) (*Classifier, error) {
	if err := CheckDeclared(failures); err != nil {
		return nil, err
	}
	c := &Classifier{}
	for _, f := range failures {
		c.patterns, c.classes = append(c.patterns, regexp.MustCompile(f.Pattern)), append(c.classes, Class(f.Class))
	}
	return c, nil
}

// Write looks at every complete line; it never fails, so the tool never blocks on it.
func (c *Classifier) Write(p []byte) (int, error) {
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

func (c *Classifier) match() {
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

// Failed classes a program's failure: the declared class its standard error showed, else ToolFailed.
func (c *Classifier) Failed(err error) error {
	if len(c.line) > 0 {
		c.match()
	}
	if c.class != "" {
		return Classed(c.class, err)
	}
	return Classed(ToolFailed, err)
}
