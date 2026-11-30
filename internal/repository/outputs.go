package repository

import (
	"fmt"
	"regexp"
	"strings"
)

// OutputCheckPrefix starts the manifest's checks that hold a point's capture outputs: output/<name> holds the value of
// the capture step output <name>, which a restore, verify or into step of the point reads as $(point.outputs.<name>).
// The manifest is not encrypted, so an output is a short word, such as a run's ID or a sequence number, never data.
const OutputCheckPrefix = "output/"

var (
	outputName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`)
	outputWord = regexp.MustCompile(`^[A-Za-z0-9:._+-]{1,128}$`)
)

// ValidateOutputs checks that every output has a name of the procedure's form and a short word as its value.
func ValidateOutputs(outputs map[string]string) error {
	for name, value := range outputs {
		if !outputName.MatchString(name) {
			return fmt.Errorf("output name %q is no name of letters, digits, _ and -", name)
		}
		if !outputWord.MatchString(value) {
			return fmt.Errorf("output %s is no word of up to 128 letters, digits and :._+-, which the manifest may record", name)
		}
	}
	return nil
}

// OutputsOf are the capture outputs a manifest records, by name; none for a point sealed before points recorded them.
func OutputsOf(m *Manifest) map[string]string {
	out := map[string]string{}
	for k, v := range m.Checks {
		if name, ok := strings.CutPrefix(k, OutputCheckPrefix); ok {
			out[name] = v
		}
	}
	return out
}
