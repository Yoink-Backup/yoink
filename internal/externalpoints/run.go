package externalpoints

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"
)

// MaxOutput bounds a list step's standard output: a listing of some thousand points is a few megabytes.
const MaxOutput = 64 << 20

// StepPlan is what one step's container runs: the tool's argument vector, the variables it adds to the container's
// environment, and the file under the work directory its standard output becomes (a list step always names one).
type StepPlan struct {
	Exec   []string          `json:"exec"`
	Env    map[string]string `json:"env,omitempty"`
	Stdout string            `json:"stdout,omitempty"`
	// ForEach runs the step once per item of a list (list, restore and close steps); with Stdout, the file maps each
	// item's key to what the tool printed for it.
	ForEach *ForEach `json:"forEach,omitempty"`
	// Failures are a list step's declared failures: the lines of its tool's standard error that mean a class of the
	// failure catalog. A restore, verify, release or inspect step's are its ActionPlan's.
	Failures []failure.Declared `json:"failures,omitempty"`
}

// RetryWaits are the pauses before a list step runs its tool again, for the same item, after a run failed with a
// declared transient class (failure.Transient), such as a resource that was being deleted: one run more per pause.
var RetryWaits = []time.Duration{10 * time.Second, 30 * time.Second, 60 * time.Second, 90 * time.Second}

// RunStep runs a list step's tool and keeps its standard output as the plan's file under work, whole and only when
// the tool succeeded; the tool's standard error goes to stderr. It never replaces a file. A run, or an item's run,
// that fails with a line of a declared failure whose class is transient runs again after each of waits in turn; the
// step's failure carries the declared class its tool's last run showed.
func RunStep(ctx context.Context, plan StepPlan, work string, stderr io.Writer, waits []time.Duration) error {
	if plan.Stdout == "" {
		return errors.New("the list step names no file for its output")
	}
	if err := failure.CheckDeclared(plan.Failures); err != nil {
		return fmt.Errorf("the list step's failures: %w", err)
	}
	opts := toolOptions{failures: plan.Failures, waits: waits}
	if plan.ForEach != nil {
		return runEach(ctx, *plan.ForEach, plan, work, io.Discard, stderr, opts)
	}
	return runRetrying(ctx, plan, "", work, io.Discard, stderr, opts)
}

// toolOptions are how a step runs its tool beyond its plan: whether its file may be replaced, and the values that
// never reach anything the tool writes.
type toolOptions struct {
	replace bool
	secrets []string
	// check refuses a step before any tool starts, such as one that still names a value nobody gave it.
	check func(StepPlan) error
	// failures class a failed run by its standard error; a run whose class is transient runs again after each of
	// waits (runRetrying).
	failures []failure.Declared
	waits    []time.Duration
}

// runRetrying runs a step's tool (runTool) and, while a run fails with a line of a declared failure whose class is
// transient, runs it again after the options' next pause, saying so on stderr for the item label names (none for a
// step without forEach). Its failure carries the declared class its last run showed; one no declared failure matched
// stays unclassed.
func runRetrying(ctx context.Context, plan StepPlan, label, work string, stdout, stderr io.Writer, opts toolOptions) error {
	for attempt := 0; ; attempt++ {
		classes, err := failure.NewClassifier(opts.failures)
		if err != nil {
			return err
		}
		err = runTool(ctx, plan, work, stdout, io.MultiWriter(stderr, classes), opts)
		if err == nil {
			return nil
		}
		class := failure.ClassOf(classes.Failed(err))
		if class == failure.ToolFailed {
			return err
		}
		err = failure.Classed(class, err)
		if !failure.Transient(class) || attempt >= len(opts.waits) || ctx.Err() != nil {
			return err
		}
		item := ""
		if label != "" {
			item = " for " + label
		}
		fmt.Fprintf(stderr, "the run%s failed with %s (%v): running it again in %s\n", item, class, err, opts.waits[attempt])
		select {
		case <-ctx.Done():
			return err
		case <-time.After(opts.waits[attempt]):
		}
	}
}

// writeWork writes a file of the work directory whole, replacing one only when replace says so.
func writeWork(work, name string, raw []byte, replace bool) error {
	target := filepath.Join(work, name)
	if _, err := os.Lstat(target); err == nil && !replace {
		return fmt.Errorf("%s exists already", name)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".list-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// runTool runs a step's tool. Its standard output becomes the plan's file under work, whole and only when the tool
// succeeded, replacing a file only when the options say so; without a file it goes to stdout. The tool's standard
// error goes to stderr. The options' secrets are redacted from both, and the tool never inherits a run secret's
// variable.
func runTool(ctx context.Context, plan StepPlan, work string, stdout, stderr io.Writer, opts toolOptions) error {
	if len(plan.Exec) == 0 || plan.Exec[0] == "" {
		return errors.New("the step names no command")
	}
	cmd := exec.CommandContext(ctx, plan.Exec[0], plan.Exec[1:]...)
	cmd.Env = toolEnv(plan.Env)
	errs := Redactor(stderr, opts.secrets)
	defer errs.Flush()
	cmd.Stderr = errs
	if plan.Stdout == "" {
		out := Redactor(stdout, opts.secrets)
		cmd.Stdout = out
		err := cmd.Run()
		if ferr := out.Flush(); err == nil {
			err = ferr
		}
		if err != nil {
			return fmt.Errorf("%s: %w", plan.Exec[0], err)
		}
		return nil
	}
	name, err := workFile(plan.Stdout)
	if err != nil {
		return err
	}
	target := filepath.Join(work, name)
	if _, err := os.Lstat(target); err == nil && !opts.replace {
		return fmt.Errorf("%s exists already", plan.Stdout)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".list-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	out := &limited{w: tmp, left: MaxOutput}
	redacted := Redactor(out, opts.secrets)
	cmd.Stdout = redacted
	err = cmd.Run()
	if err == nil {
		err = redacted.Flush()
	}
	if err != nil {
		if out.over {
			return fmt.Errorf("%s printed more than %d bytes", plan.Exec[0], MaxOutput)
		}
		return fmt.Errorf("%s: %w", plan.Exec[0], err)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// workFile is a file's clean path below the work directory, from its name there or its path under /work.
func workFile(name string) (string, error) {
	name = strings.TrimPrefix(name, "/work/")
	if name == "" || !filepath.IsLocal(name) {
		return "", fmt.Errorf("%q is no file of the work directory", name)
	}
	return name, nil
}

// limited writes at most left bytes and fails the write that exceeds them.
type limited struct {
	w    io.Writer
	left int64
	over bool
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, errors.New("output limit exceeded")
	}
	l.left -= int64(len(p))
	return l.w.Write(p)
}

// Report maps the files the list steps left under work to a listing and writes it as the listing's report: one JSON
// line per point, one per schedule and a last line that counts and digests the lines before it, so a reader tells a
// whole report from one cut short. It is the list Job's result, which the coordinator reads from the container's log.
func Report(m Mapping, work string, w io.Writer) error {
	files := map[string][]byte{}
	names := []string{m.Points.From}
	if m.Schedule != nil {
		names = append(names, m.Schedule.From)
	}
	if m.Copies != nil && !slices.Contains(names, m.Copies.From) {
		names = append(names, m.Copies.From)
	}
	if m.Copies != nil && m.Copies.Restricted != nil && !slices.Contains(names, m.Copies.Restricted.From) {
		names = append(names, m.Copies.Restricted.From)
	}
	for _, from := range names {
		name, err := workFile(from)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(work, name))
		if err != nil {
			return fmt.Errorf("%s: the list action wrote no such file", from)
		}
		files[from] = raw
	}
	l, err := Map(m, files)
	if err != nil {
		return err
	}
	return WriteReport(l, w)
}

// reportLine is one line of a listing's report.
type reportLine struct {
	Point    *Point    `json:"point,omitempty"`
	Schedule *Schedule `json:"schedule,omitempty"`
	// Found is a copy a listing holds; Unattributed counts its points of no resource.
	Found        *ListedCopy `json:"found,omitempty"`
	Unattributed *int        `json:"unattributed,omitempty"`
	// Copy and Failed are a run's report's (ReportRun).
	Copy   *Copy        `json:"copy,omitempty"`
	Failed *StepFailure `json:"failed,omitempty"`
	End    *struct {
		Lines  int    `json:"lines"`
		SHA256 string `json:"sha256"`
	} `json:"end,omitempty"`
}

// WriteReport writes a listing as its report (Report).
func WriteReport(l Listing, w io.Writer) error {
	var lines []reportLine
	for _, p := range l.Points {
		lines = append(lines, reportLine{Point: &p})
	}
	for _, s := range l.Schedules {
		lines = append(lines, reportLine{Schedule: &s})
	}
	for _, c := range l.Copies {
		lines = append(lines, reportLine{Found: &c})
	}
	if l.Unattributed > 0 {
		lines = append(lines, reportLine{Unattributed: &l.Unattributed})
	}
	return writeLines(lines, w)
}

// reportMarker starts every line of a report. A report is read from its container's log, where whatever else the
// program writes, such as its start-up line or a warning, stands beside it: only marked lines are the report's.
const reportMarker = "yoink-report "

// writeLines writes a report: one marked JSON line each and a last line that counts and digests them.
func writeLines(lines []reportLine, w io.Writer) error {
	sum := sha256.New()
	for _, v := range lines {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		sum.Write(raw)
		if _, err := w.Write(append([]byte(reportMarker), raw...)); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(reportLine{End: &struct {
		Lines  int    `json:"lines"`
		SHA256 string `json:"sha256"`
	}{len(lines), fmt.Sprintf("%x", sum.Sum(nil))}})
	if err != nil {
		return err
	}
	_, err = w.Write(append(append([]byte(reportMarker), raw...), '\n'))
	return err
}

// ReadReport reads a listing back from its report. A report without its last line, or whose lines differ from what
// that line counts and digests, is an error: a log cut short is no listing.
func ReadReport(r io.Reader) (Listing, error) {
	var l Listing
	err := readLines(r, "listing", func(v reportLine) bool {
		switch {
		case v.Point != nil:
			l.Points = append(l.Points, *v.Point)
		case v.Schedule != nil:
			l.Schedules = append(l.Schedules, *v.Schedule)
		case v.Found != nil:
			l.Copies = append(l.Copies, *v.Found)
		case v.Unattributed != nil:
			l.Unattributed = *v.Unattributed
		default:
			return false
		}
		return true
	})
	if err != nil {
		return Listing{}, err
	}
	return l, nil
}

// readLines reads a report's marked lines up to its last one, which must count and digest them; take refuses a line
// that is none of the report's. A line without the marker is the program's own, never the report's, and is skipped.
func readLines(r io.Reader, what string, take func(reportLine) bool) error {
	sum := sha256.New()
	lines := 0
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	for scan.Scan() {
		raw, marked := bytes.CutPrefix(scan.Bytes(), []byte(reportMarker))
		if !marked {
			continue
		}
		var v reportLine
		if err := json.Unmarshal(raw, &v); err != nil {
			return fmt.Errorf("line %d of the %s's report is no JSON", lines+1, what)
		}
		if v.End != nil {
			if v.End.Lines != lines || v.End.SHA256 != fmt.Sprintf("%x", sum.Sum(nil)) {
				return fmt.Errorf("the %s's report differs from what its last line counts", what)
			}
			return nil
		}
		if !take(v) {
			return fmt.Errorf("line %d of the %s's report holds nothing of a %s", lines+1, what, what)
		}
		sum.Write(raw)
		sum.Write([]byte{'\n'})
		lines++
	}
	if err := scan.Err(); err != nil {
		return err
	}
	return fmt.Errorf("the %s's report ends without its last line", what)
}
