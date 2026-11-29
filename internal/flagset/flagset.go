// Package flagset makes the commands' flag sets, so that a deployment's check (`yoink check-deployment`) can parse
// the arguments it renders with exactly the flag sets the commands parse.
package flagset

import (
	"errors"
	"flag"
	"io"
	"slices"
	"sync"
)

var (
	mu        sync.Mutex
	recording *[]*flag.FlagSet
)

// New is flag.NewFlagSet. While Capture runs, it also records the set and silences its usage text.
func New(name string, handling flag.ErrorHandling) *flag.FlagSet {
	fs := flag.NewFlagSet(name, handling)
	mu.Lock()
	defer mu.Unlock()
	if recording != nil {
		fs.SetOutput(io.Discard)
		*recording = append(*recording, fs)
	}
	return fs
}

// Capture runs one command line, which asks for help, and returns the set it parsed: the command's flags. It fails when
// the command line parsed no set, as it then stopped before it read its flags and its sets may lack flags it adds later,
// and when it parsed more than one, as it is then unclear which one takes the arguments. Command lines are captured one
// at a time.
func Capture(run func()) (*flag.FlagSet, error) {
	var sets []*flag.FlagSet
	mu.Lock()
	recording = &sets
	mu.Unlock()
	defer func() {
		mu.Lock()
		recording = nil
		mu.Unlock()
	}()
	run()
	parsed := slices.DeleteFunc(sets, func(fs *flag.FlagSet) bool { return !fs.Parsed() })
	switch len(parsed) {
	case 0:
		return nil, errors.New("the command parsed no flag set")
	case 1:
		return parsed[0], nil
	default:
		return nil, errors.New("the command parsed more than one flag set")
	}
}
