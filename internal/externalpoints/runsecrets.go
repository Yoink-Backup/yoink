package externalpoints

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"regexp"
	"slices"
	"strings"
)

// runSecretEnvPrefix starts the variable a step's container reads a run secret from. The tool never inherits it.
const runSecretEnvPrefix = "YOINK_RUN_"

// redactedMark stands in for a run secret in everything a step writes.
const redactedMark = "[redacted]"

// RunSecretEnv is the variable a step's container reads the run secret of that name from.
func RunSecretEnv(name string) string {
	return runSecretEnvPrefix + strings.ToUpper(name)
}

// The characters of a run secret: letters, digits and the special characters that need no quoting in an argument,
// the environment or a URL (RFC 3986's unreserved ones).
const (
	runSecretLength  = 32
	runSecretLower   = "abcdefghijklmnopqrstuvwxyz"
	runSecretUpper   = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	runSecretDigits  = "0123456789"
	runSecretSpecial = "-_.~"
)

// NewRunSecret is a fresh value of a run secret: 32 characters from the system's random source, each drawn uniformly
// from letters, digits and -_.~, with at least one of each of the four classes, as a password rule may ask. A value
// that lacks a class is drawn again whole, so the values stay uniform among those that hold all four.
func NewRunSecret() string {
	alphabet := runSecretLower + runSecretUpper + runSecretDigits + runSecretSpecial
	for {
		b := make([]byte, runSecretLength)
		for i := range b {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
			if err != nil {
				panic(err) // crypto/rand does not fail
			}
			b[i] = alphabet[n.Int64()]
		}
		v := string(b)
		if strings.ContainsAny(v, runSecretLower) && strings.ContainsAny(v, runSecretUpper) &&
			strings.ContainsAny(v, runSecretDigits) && strings.ContainsAny(v, runSecretSpecial) {
			return v
		}
	}
}

var runPlaceholder = regexp.MustCompile(`\$\(run\.([a-z][a-z0-9]*)\)`)

// NamesRunSecrets are the run secrets a step names as $(run.<name>) in its environment, the one place a step reads
// them, sorted.
func NamesRunSecrets(env map[string]string) []string {
	var names []string
	for _, v := range slices.Collect(maps.Values(env)) {
		for _, m := range runPlaceholder.FindAllStringSubmatch(v, -1) {
			names = append(names, m[1])
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// runSecrets reads the values of the run secrets a step is given, from its container's variables. Only restore,
// verify and close steps are given any.
func runSecrets(plan ActionPlan) (map[string]string, error) {
	if len(plan.RunSecrets) == 0 {
		return nil, nil
	}
	switch plan.Action {
	case ActionRestore, ActionVerify, ActionClose:
	default:
		return nil, fmt.Errorf("a %s step is given no run secret", plan.Action)
	}
	values := map[string]string{}
	for _, name := range plan.RunSecrets {
		v := os.Getenv(RunSecretEnv(name))
		if v == "" {
			return nil, fmt.Errorf("the run secret $(run.%s) is not in the step's environment", name)
		}
		values[name] = v
	}
	return values, nil
}

// expandRunSecrets fills a step's $(run.<name>) in its environment with the values it is given. An argument is never
// filled, since the system's process list shows a process's arguments: one that names a run secret stays, as does a
// name the step is not given, so the step refuses to start.
func expandRunSecrets(step StepPlan, values map[string]string) StepPlan {
	if len(values) == 0 {
		return step
	}
	expand := func(v string) string {
		return runPlaceholder.ReplaceAllStringFunc(v, func(m string) string {
			if value, ok := values[runPlaceholder.FindStringSubmatch(m)[1]]; ok {
				return value
			}
			return m
		})
	}
	out := StepPlan{Stdout: step.Stdout, ForEach: step.ForEach, Exec: slices.Clone(step.Exec), Env: map[string]string{}}
	for k, v := range step.Env {
		out.Env[k] = expand(v)
	}
	return out
}

// ArgumentRunSecret is the first $(run.<name>) a step's arguments name, or "": a run secret reaches a tool only
// through its environment.
func ArgumentRunSecret(exec []string) string {
	for _, arg := range exec {
		if m := runPlaceholder.FindString(arg); m != "" {
			return m
		}
	}
	return ""
}

// toolEnv is the tool's environment: the container's without the run secrets' variables, which only the step's
// program reads, and the step's own variables.
func toolEnv(own map[string]string) []string {
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, runSecretEnvPrefix) })
	for k, v := range own {
		env = append(env, k+"="+v)
	}
	return env
}

// RedactingWriter writes through to its writer with every one of its values replaced by a mark, also a value split
// across writes. It holds back the last bytes that may begin a value until Flush.
type RedactingWriter struct {
	w      io.Writer
	values [][]byte
	keep   int
	buf    []byte
}

// Redactor wraps w so that none of values reaches it.
func Redactor(w io.Writer, values []string) *RedactingWriter {
	r := &RedactingWriter{w: w}
	for _, v := range values {
		if v != "" {
			r.values = append(r.values, []byte(v))
			r.keep = max(r.keep, len(v)-1)
		}
	}
	return r
}

// Write redacts and writes what can no longer be the start of a value.
func (r *RedactingWriter) Write(p []byte) (int, error) {
	if len(r.values) == 0 {
		return r.w.Write(p)
	}
	r.buf = append(r.buf, p...)
	for _, v := range r.values {
		r.buf = bytes.ReplaceAll(r.buf, v, []byte(redactedMark))
	}
	if n := len(r.buf) - r.keep; n > 0 {
		if _, err := r.w.Write(r.buf[:n]); err != nil {
			return 0, err
		}
		r.buf = append(r.buf[:0], r.buf[n:]...)
	}
	return len(p), nil
}

// Flush writes what is held back.
func (r *RedactingWriter) Flush() error {
	if len(r.buf) == 0 {
		return nil
	}
	_, err := r.w.Write(r.buf)
	r.buf = r.buf[:0]
	return err
}

// redact replaces every value in a message.
func redact(s string, values map[string]string) string {
	for _, v := range values {
		if v != "" {
			s = strings.ReplaceAll(s, v, redactedMark)
		}
	}
	return s
}
