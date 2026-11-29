package flagset

import (
	"flag"
	"testing"
)

// Capture returns the set a command line made and parsed, and records sets only while it runs.
func TestCaptureReturnsTheSetACommandParsed(t *testing.T) {
	fs, err := Capture(func() {
		New("unused", flag.ContinueOnError)
		fs := New("broker", flag.ContinueOnError)
		fs.String("cluster", "", "")
		if err := fs.Parse([]string{"-h"}); err != flag.ErrHelp {
			t.Errorf("parse: %v", err)
		}
	})
	if err != nil || fs.Name() != "broker" || fs.Lookup("cluster") == nil {
		t.Fatalf("set %v, err %v", fs, err)
	}
	if err := fs.Parse([]string{"--cluster=a"}); err != nil || fs.Lookup("cluster").Value.String() != "a" {
		t.Errorf("parse again: %v", err)
	}
	New("outside", flag.ContinueOnError)
	if fs, err := Capture(func() {}); err == nil || fs != nil {
		t.Errorf("a command line that makes no set: set %v, err %v", fs, err)
	}
}

// A set the command made but never parsed proves nothing: the command stopped before it read its flags, so the set
// may lack the ones it adds later. Two parsed sets leave open which one takes the arguments.
func TestCaptureRefusesNoParsedSetAndTwo(t *testing.T) {
	if _, err := Capture(func() { New("tofu-state", flag.ContinueOnError).String("url", "", "") }); err == nil {
		t.Error("an unparsed set: no error")
	}
	two := func() {
		for _, name := range []string{"a", "b"} {
			_ = New(name, flag.ContinueOnError).Parse([]string{"-h"})
		}
	}
	if _, err := Capture(two); err == nil {
		t.Error("two parsed sets: no error")
	}
}
