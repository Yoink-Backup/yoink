package externalpoints

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// CopyPrefix starts the name of every copy a restore of an external point makes. The coordinator names the copy, the
// restore step's output must report that name back, and a release only ever names such a copy: a mapping that reads
// another object's ID yields no copy, so a release cannot name a live store.
const CopyPrefix = "yoink-copy-"

// CopyName names the copy a Restore makes, after the Restore's UID.
func CopyName(uid string) string {
	id := strings.ToLower(strings.ReplaceAll(uid, "-", ""))
	if len(id) > 12 {
		id = id[:12]
	}
	return CopyPrefix + id
}

// The actions whose steps RunAction runs.
const (
	ActionRestore = "restore"
	ActionVerify  = "verify"
	ActionRelease = "release"
	// ActionClose closes the public access of a copy that is kept.
	ActionClose = "close"
)

// CopyMapping is a procedure's spec.externalPoints.copy: where a restore step's output names the copy it made, and
// where a later step's output says what became of it.
type CopyMapping struct {
	// From is the file under /work the step that makes the copy writes; ID and Name are the paths of the copy's name at
	// its maker's and of the name it was made under.
	From string `json:"from"`
	ID   string `json:"id"`
	Name string `json:"name"`
	// State is where a later restore step's output holds the finished copy.
	State *CopyStateMapping `json:"state,omitempty"`
}

// CopyStateMapping says where a file of the restore action holds the finished copy: the values the verify and release
// steps read of it, and whether it is still reachable publicly.
type CopyStateMapping struct {
	From    string            `json:"from"`
	Outputs map[string]string `json:"outputs,omitempty"`
	// Public holds while the copy is reachable from outside its private network. Without it, or before a step wrote
	// the file, the copy counts as public.
	Public *Condition `json:"public,omitempty"`
}

// Condition holds for a document when it has a value at Path, equal to Equals when that is set; with Items, when any
// item of the list there has.
type Condition struct {
	Items  string `json:"items,omitempty"`
	Path   string `json:"path"`
	Equals string `json:"equals,omitempty"`
}

// Copy is the copy a restore of an external point made, as the restore's steps reported it.
type Copy struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Outputs map[string]string `json:"outputs,omitempty"`
	// Public is true unless a restore step showed the copy reachable only privately.
	Public bool `json:"public"`
	// Created is when the step that made the copy started, PrivateSince when the step that showed it reachable only
	// privately ended: the time between them is the longest the copy was reachable publicly.
	Created      time.Time `json:"created,omitzero"`
	PrivateSince time.Time `json:"privateSince,omitzero"`
}

// StepFailure is the step that ended a restore action, and why.
type StepFailure struct {
	Step    string `json:"step"`
	Message string `json:"message"`
}

// RunReport is what a restore action's Job reports: the copy, when its steps made one, and the step that failed.
type RunReport struct {
	Copy   *Copy        `json:"copy,omitempty"`
	Failed *StepFailure `json:"failed,omitempty"`
}

// CheckCopy is the guard before every release: the copy carries the name the coordinator gave this run's copy, with
// the fixed prefix, and an ID that is none of the forbidden ones (the store's own resource, the point restored from).
func CheckCopy(c Copy, expected string, forbidden ...string) error {
	switch {
	case c.ID == "":
		return errors.New("the restore reported no ID of a copy")
	case !strings.HasPrefix(expected, CopyPrefix) || len(expected) == len(CopyPrefix):
		return fmt.Errorf("%q is no name of a copy: it lacks the prefix %s", expected, CopyPrefix)
	case c.Name != expected:
		return fmt.Errorf("the restore reported %q, not this run's copy %s", c.Name, expected)
	}
	for _, id := range forbidden {
		if id != "" && c.ID == id {
			return fmt.Errorf("the restore reported the ID %s, which is the store's own or the point's, not a copy's", c.ID)
		}
	}
	return nil
}

// ActionPlan is what one step of a restore, verify or release action runs.
type ActionPlan struct {
	StepPlan
	Action string `json:"action"`
	// Step names the step in a failure.
	Step           string `json:"step,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
	// Copy is a restore's mapping of the copy: a step after the one that makes the copy reads $(copy.id) through it.
	Copy *CopyMapping `json:"copy,omitempty"`
	// CopyName is the name the coordinator gave the copy, CopyID the ID a release names.
	CopyName string `json:"copyName,omitempty"`
	CopyID   string `json:"copyID,omitempty"`
}

// ReportPlan is what the last container of an action's Job reports from: a restore's from the copy's mapping, a
// close's from the state of the copy the coordinator names by CopyID.
type ReportPlan struct {
	Copy     *CopyMapping `json:"copy,omitempty"`
	CopyName string       `json:"copyName,omitempty"`
	// State and CopyID are a close's: the file its steps wrote again says whether the copy is still public.
	State  *CopyStateMapping `json:"state,omitempty"`
	CopyID string            `json:"copyID,omitempty"`
}

// The run's own files under the work directory, which no step can write: a step's file never starts with a dot.
const (
	failedFile = ".yoink/failed.json"
	timesFile  = ".yoink/times.json"
)

type copyTimes struct {
	Created      time.Time `json:"created,omitzero"`
	PrivateSince time.Time `json:"privateSince,omitzero"`
}

var placeholder = regexp.MustCompile(`\$\(([^)]*)\)`)

// RunAction runs one step of a restore, verify or release action in the tool's own image.
//
// A release or close step starts only for a copy: without the copy's ID or its prefixed name it refuses, whatever its
// command names. A restore step that fails ends its container without an error and keeps the steps after it from running, so
// the Job's last container still reports the copy made so far, which must be released; a verify or release step that
// fails is its container's failure. A step that still names a value nobody gave it never starts its tool.
func RunAction(ctx context.Context, plan ActionPlan, work string, stdout, stderr io.Writer, now func() time.Time) error {
	soft := plan.Action == ActionRestore
	if plan.Action == ActionRelease || plan.Action == ActionClose {
		if err := CheckCopy(Copy{ID: plan.CopyID, Name: plan.CopyName}, plan.CopyName); err != nil {
			return fmt.Errorf("the %s step refuses to start: %w", plan.Action, err)
		}
	}
	if soft {
		if _, err := os.Stat(filepath.Join(work, failedFile)); err == nil {
			fmt.Fprintln(stderr, "skipped: an earlier restore step failed")
			return nil
		}
	}
	started := now()
	err := runAction(ctx, plan, work, stdout, stderr)
	if !soft {
		return err
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return writeState(work, failedFile, StepFailure{Step: plan.Step, Message: err.Error()})
	}
	if plan.Copy == nil {
		return nil
	}
	// what the steps so far show of the copy decides its times; a copy that does not read yet is the report's to say
	c, err := readCopy(*plan.Copy, plan.CopyName, work)
	if err != nil || c == nil {
		return nil
	}
	var times copyTimes
	readOwn(work, timesFile, &times)
	before := times
	if times.Created.IsZero() {
		times.Created = started.UTC()
	}
	if !c.Public && times.PrivateSince.IsZero() {
		times.PrivateSince = now().UTC()
	}
	if times == before {
		return nil
	}
	return writeState(work, timesFile, times)
}

func runAction(ctx context.Context, plan ActionPlan, work string, stdout, stderr io.Writer) error {
	step := plan.StepPlan
	if plan.Action == ActionRestore && plan.Copy != nil {
		// $(copy.id) is known once the step that makes the copy wrote its file
		id := func() (string, error) {
			c, err := readCopy(*plan.Copy, plan.CopyName, work)
			if err != nil {
				return "", err
			}
			if c == nil {
				return "", fmt.Errorf("$(copy.id) is read before a restore step wrote %s", plan.Copy.From)
			}
			return c.ID, nil
		}
		var err error
		step.Exec = make([]string, len(plan.Exec))
		for i, arg := range plan.Exec {
			if step.Exec[i], err = expandCopyID(arg, id); err != nil {
				return err
			}
		}
		step.Env = map[string]string{}
		for k, v := range plan.Env {
			if step.Env[k], err = expandCopyID(v, id); err != nil {
				return err
			}
		}
	}
	for _, v := range step.Exec {
		if m := placeholder.FindString(v); m != "" {
			return fmt.Errorf("the step names %s, which it was not given", m)
		}
	}
	for _, v := range step.Env {
		if m := placeholder.FindString(v); m != "" {
			return fmt.Errorf("the step names %s, which it was not given", m)
		}
	}
	if plan.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(plan.TimeoutSeconds)*time.Second)
		defer cancel()
	}
	err := runTool(ctx, step, work, stdout, stderr)
	if err != nil && ctx.Err() == context.DeadlineExceeded && plan.TimeoutSeconds > 0 {
		return fmt.Errorf("%s was ended after its %d seconds", step.Exec[0], plan.TimeoutSeconds)
	}
	return err
}

func expandCopyID(value string, id func() (string, error)) (string, error) {
	if !strings.Contains(value, "$(copy.id)") {
		return value, nil
	}
	v, err := id()
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(value, "$(copy.id)", v), nil
}

// readCopy reads the copy from the restore steps' files; nil before a step wrote the mapping's file. A copy without
// its ID, or under another name than the one the coordinator gave it, is an error and never a copy.
func readCopy(m CopyMapping, expected, work string) (*Copy, error) {
	doc, err := document(work, m.From)
	if err != nil || doc == nil {
		return nil, err
	}
	c := &Copy{Public: true}
	if c.ID, err = text(doc, m.ID, true); err != nil {
		return nil, fmt.Errorf("%s: %s: %w", m.From, m.ID, err)
	}
	if c.Name, err = text(doc, m.Name, true); err != nil {
		return nil, fmt.Errorf("%s: %s: %w", m.From, m.Name, err)
	}
	if err := CheckCopy(*c, expected); err != nil {
		return nil, fmt.Errorf("%s: %w", m.From, err)
	}
	if m.State == nil {
		return c, nil
	}
	if err := readState(c, *m.State, work); err != nil {
		return nil, err
	}
	return c, nil
}

// readState reads what a state file says of a copy: its outputs, and whether it is still public. Before a step wrote
// the file, and without a public condition, the copy stays public.
func readState(c *Copy, m CopyStateMapping, work string) error {
	state, err := document(work, m.From)
	if err != nil || state == nil {
		return err
	}
	for name, path := range m.Outputs {
		v, err := text(state, path, false)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", m.From, path, err)
		}
		if v != "" {
			if c.Outputs == nil {
				c.Outputs = map[string]string{}
			}
			c.Outputs[name] = v
		}
	}
	if m.Public != nil {
		c.Public = m.Public.holds(state)
	}
	return nil
}

// holds reports whether the condition holds for a document.
func (c Condition) holds(doc map[string]any) bool {
	match := func(item map[string]any) bool {
		_, ok := field(item, c.Path)
		if !ok {
			return false
		}
		if c.Equals == "" {
			return true
		}
		s, err := text(item, c.Path, false)
		return err == nil && s == c.Equals
	}
	if c.Items == "" {
		return match(doc)
	}
	list, _ := field(doc, c.Items)
	items, _ := list.([]any)
	for _, v := range items {
		if item, ok := v.(map[string]any); ok && match(item) {
			return true
		}
	}
	return false
}

// document is the JSON object a file of the work directory holds; nil when no step wrote the file.
func document(work, from string) (map[string]any, error) {
	name, err := workFile(from)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(work, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return nil, fmt.Errorf("%s: no JSON object", from)
	}
	return doc, nil
}

func writeState(work, name string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	target := filepath.Join(work, name)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// readOwn reads one of the run's own files; a missing one leaves v as it is.
func readOwn(work, name string, v any) bool {
	raw, err := os.ReadFile(filepath.Join(work, name))
	return err == nil && json.Unmarshal(raw, v) == nil
}

// ReportRun ends an action's Job: it writes what the steps left under work as the run's report, the copy a restore
// made or a close left and the step that failed, with a last line that counts and digests the lines before it. A restore whose steps
// failed, or that names no copy, is ReportRun's error after the report is written, so the Job fails and the
// coordinator still reads what to release.
func ReportRun(plan ReportPlan, work string, w io.Writer) error {
	var report RunReport
	var failed StepFailure
	if readOwn(work, failedFile, &failed) {
		report.Failed = &failed
	}
	if plan.Copy != nil {
		c, err := readCopy(*plan.Copy, plan.CopyName, work)
		switch {
		case err != nil && report.Failed == nil:
			report.Failed = &StepFailure{Step: "report", Message: err.Error()}
		case err == nil && c == nil && report.Failed == nil:
			report.Failed = &StepFailure{Step: "report", Message: fmt.Sprintf("no restore step wrote %s, which names the copy", plan.Copy.From)}
		case err == nil && c != nil:
			var times copyTimes
			readOwn(work, timesFile, &times)
			c.Created, c.PrivateSince = times.Created, times.PrivateSince
			if c.Public {
				c.PrivateSince = time.Time{}
			}
			report.Copy = c
		}
	}
	if plan.State != nil {
		// a close: the copy the coordinator named, as the file the close steps wrote again shows it
		c := &Copy{ID: plan.CopyID, Name: plan.CopyName, Public: true}
		err := CheckCopy(*c, plan.CopyName)
		if err == nil {
			err = readState(c, *plan.State, work)
		}
		switch {
		case err != nil && report.Failed == nil:
			report.Failed = &StepFailure{Step: "report", Message: err.Error()}
		case err == nil:
			report.Copy = c
		}
	}
	if err := WriteRunReport(report, w); err != nil {
		return err
	}
	if f := report.Failed; f != nil {
		return fmt.Errorf("%s failed: %s", f.Step, f.Message)
	}
	return nil
}

// WriteRunReport writes a run's report (ReportRun).
func WriteRunReport(report RunReport, w io.Writer) error {
	var lines []reportLine
	if report.Copy != nil {
		lines = append(lines, reportLine{Copy: report.Copy})
	}
	if report.Failed != nil {
		lines = append(lines, reportLine{Failed: report.Failed})
	}
	return writeLines(lines, w)
}

// ReadRunReport reads a run's report back (ReportRun). A report cut short is an error, never a report without a copy.
func ReadRunReport(r io.Reader) (RunReport, error) {
	var report RunReport
	err := readLines(r, "run", func(v reportLine) bool {
		switch {
		case v.Copy != nil && report.Copy == nil:
			report.Copy = v.Copy
		case v.Failed != nil && report.Failed == nil:
			report.Failed = v.Failed
		default:
			return false
		}
		return true
	})
	if err != nil {
		return RunReport{}, err
	}
	return report, nil
}
