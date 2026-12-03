// Package shell formats arguments for commands shown to operators.
package shell

import (
	"regexp"
	"strings"
)

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._:/-]+$`)

// Word quotes a value as one POSIX shell argument, leaving plain words readable.
func Word(value string) string {
	if plainWord.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
