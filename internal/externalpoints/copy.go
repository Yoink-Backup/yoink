package externalpoints

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"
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
	// ActionInspect reads, right before a step that acts on the copy, the object its ID names at the maker's.
	ActionInspect = "inspect"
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
	// Inspect is where the inspect step's output names the object it read by the copy's ID.
	Inspect *InspectMapping `json:"inspect,omitempty"`
}

// InspectMapping says where the inspect step's file names the object the step read at the points' maker by the copy's
// ID: that object's ID and the name it was made under.
type InspectMapping struct {
	From string `json:"from"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

// CopyStateMapping says where a file of the restore action holds the finished copy: the values the verify and release
// steps read of it, and whether it is still reachable publicly.
type CopyStateMapping struct {
	From    string            `json:"from"`
	Outputs map[string]string `json:"outputs,omitempty"`
	// Public holds while the copy is reachable from outside its private network. Without it, or before a step wrote
	// the file, the copy counts as public.
	Public *Condition `json:"public,omitempty"`
	// Restricted says where the copy's access list stands: a public copy whose list admits only addresses within
	// AllowedAddresses is restricted, reachable but not exposed.
	Restricted *RestrictionMapping `json:"restricted,omitempty"`
	// FileOutputs are values of the copy that files other than From hold.
	FileOutputs map[string]FileOutput `json:"fileOutputs,omitempty"`
	// AllowedAddresses are the policy's (copyAccess.allowedAddresses), which the coordinator gives the steps' program.
	AllowedAddresses []string `json:"allowedAddresses,omitempty"`
}

// RestrictionMapping says where a file of the restore or close steps holds the copy's access list: the list at Items
// of the file From (the state's file when unset; the file's top level when Items is unset), each rule's address
// (an address or a CIDR) at Address.
type RestrictionMapping struct {
	From    string `json:"from,omitempty"`
	Items   string `json:"items,omitempty"`
	Address string `json:"address"`
}

// FileOutput is a value of the copy at Path of the file From.
type FileOutput struct {
	From string `json:"from"`
	Path string `json:"path"`
}

// Condition holds for a document when it has a value at Path, equal to Equals when that is set, or, with Absent, when
// it has none there; with Items, when any item of the list there does. Absent lets a public condition name what a
// private item has, so an item a tool shows otherwise than expected counts as public.
type Condition struct {
	Items  string `json:"items,omitempty"`
	Path   string `json:"path"`
	Equals string `json:"equals,omitempty"`
	Absent bool   `json:"absent,omitempty"`
}

// Copy is the copy a restore of an external point made, as the restore's steps reported it.
type Copy struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Outputs map[string]string `json:"outputs,omitempty"`
	// Public is true unless a restore step showed the copy reachable only privately.
	Public bool `json:"public"`
	// Restricted is true for a public copy whose access list admits only the policy's allowed addresses: reachable,
	// but not exposed.
	Restricted bool `json:"restricted,omitempty"`
	// Created is when the step that made the copy started, PrivateSince when the step that showed it reachable only
	// privately ended: the time between them is the longest the copy was reachable publicly.
	Created      time.Time `json:"created,omitzero"`
	PrivateSince time.Time `json:"privateSince,omitzero"`
	// ShownPublic is when the step ended whose state file first showed the copy admitting addresses beyond the
	// allowed ones (any address, without an allowed list), while no later one showed it private or restricted: the copy
	// is exposed since then. Unset while no state showed it so, such as while it is provisioned without an endpoint.
	ShownPublic time.Time `json:"shownPublic,omitzero"`
	// ExposedSeconds is how long the steps' state showed the copy so in the stretches a later step ended, each from
	// the end of the step that opened it to the end of the one that ended it; an open one is ShownPublic's.
	ExposedSeconds int64 `json:"exposedSeconds,omitempty"`
	// ExposedUntil is when the step ended whose state closed the newest of those stretches: an exposure another
	// observer saw in the same time counts once.
	ExposedUntil time.Time `json:"exposedUntil,omitzero"`
}

// StepFailure is the step that ended a restore action, and why.
type StepFailure struct {
	Step    string `json:"step"`
	Message string `json:"message"`
	// Class is the failure class one of the step's declared failures matched in its tool's standard error; empty for
	// a tool that failed otherwise.
	Class string `json:"class,omitempty"`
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
	// Inspect is an inspect step's mapping of its file; Guards and GuardsAction name the step it runs right before
	// and that step's action.
	Inspect      *InspectMapping `json:"inspect,omitempty"`
	Guards       string          `json:"guards,omitempty"`
	GuardsAction string          `json:"guardsAction,omitempty"`
	// Files are files a restore or verify step's program writes before its tool starts, by path under /tmp or the
	// work directory, such as an output of the copy that the tool reads from a file.
	Files map[string]string `json:"files,omitempty"`
	// Failures are the step's declared failures: a tool that fails with a line one of them matches fails with its class.
	Failures []failure.Declared `json:"failures,omitempty"`
	// RunSecrets are the run secrets the step names as $(run.<name>), whose values its container's variables hold
	// (RunSecretEnv); only restore, verify and close steps are given any.
	RunSecrets []string `json:"runSecrets,omitempty"`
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
	// guardFile is what the inspect step showed for the one step right after it; that step uses it up.
	guardFile = ".yoink/guard.json"
)

// guardVerdict is what an inspect step found at the points' maker: the step it ran for, and the copy it showed there.
type guardVerdict struct {
	Step string `json:"step"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type copyTimes struct {
	Created        time.Time `json:"created,omitzero"`
	PrivateSince   time.Time `json:"privateSince,omitzero"`
	ShownPublic    time.Time `json:"shownPublic,omitzero"`
	ExposedSeconds int64     `json:"exposedSeconds,omitempty"`
	ExposedUntil   time.Time `json:"exposedUntil,omitzero"`
}

var placeholder = regexp.MustCompile(`\$\(([^)]*)\)`)

// copyValue is a value of the copy a restore step reads from the restore steps' files: $(copy.id) or
// $(copy.outputs.<name>).
var copyValue = regexp.MustCompile(`\$\(copy\.(id|outputs\.[A-Za-z0-9_-]+)\)`)

// NamesCopy reports whether a restore step names a value of the copy in its arguments, environment or files, so that
// an inspect must show the copy right before it.
func NamesCopy(step StepPlan, files map[string]string) bool {
	return slices.ContainsFunc(step.Exec, copyValue.MatchString) || slices.ContainsFunc(slices.Collect(maps.Values(step.Env)), copyValue.MatchString) ||
		slices.ContainsFunc(slices.Collect(maps.Values(files)), copyValue.MatchString)
}

// RunAction runs one step of a restore, verify, release, close or inspect action in the tool's own image.
//
// A release or close step starts only for a copy: without the copy's ID or its prefixed name it refuses, whatever its
// command names. It and a restore step that names a value of the copy start their tool only right after an inspect
// step showed, at the points' maker, the object of the copy's ID under this run's name of the copy; each such step uses
// up that inspect's result. A restore step that fails ends its container without an error and keeps the steps after it from running, so
// the Job's last container still reports the copy made so far, which must be released; a verify or release step that
// fails is its container's failure. A step that still names a value nobody gave it never starts its tool.
func RunAction(ctx context.Context, plan ActionPlan, work string, stdout, stderr io.Writer, now func() time.Time) error {
	soft := plan.Action == ActionRestore || (plan.Action == ActionInspect && plan.GuardsAction == ActionRestore)
	if plan.Action == ActionRelease || plan.Action == ActionClose {
		if err := CheckCopy(Copy{ID: plan.CopyID, Name: plan.CopyName}, plan.CopyName); err != nil {
			return fmt.Errorf("the %s step refuses to start: %w", plan.Action, err)
		}
		if err := takeVerdict(work, plan.Step, plan.CopyID, plan.CopyName); err != nil {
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
	classes, err := failure.NewClassifier(plan.Failures)
	if err != nil {
		return fmt.Errorf("the %s step's failures: %w", plan.Step, err)
	}
	values, err := runSecrets(plan)
	if err == nil {
		plan.StepPlan = expandRunSecrets(plan.StepPlan, values)
		toolErr := io.MultiWriter(stderr, classes)
		if plan.Action == ActionInspect {
			err = inspect(ctx, plan, work, toolErr)
		} else {
			err = runAction(ctx, plan, work, stdout, toolErr, slices.Collect(maps.Values(values)))
		}
	}
	if err != nil && len(values) > 0 {
		// no message of the step's carries a run secret
		err = errors.New(redact(err.Error(), values))
	}
	class := ""
	if err != nil {
		if c := failure.ClassOf(classes.Failed(err)); c != failure.ToolFailed {
			class = string(c)
		}
	}
	if !soft {
		if class != "" {
			return failure.Classed(failure.Class(class), err)
		}
		return err
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return writeState(work, failedFile, StepFailure{Step: plan.Step, Message: err.Error(), Class: class})
	}
	if plan.Copy == nil || plan.Action == ActionInspect {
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
	switch shown := shownPublic(*plan.Copy, work) && !c.Restricted; {
	case shown && times.ShownPublic.IsZero():
		times.ShownPublic = now().UTC()
	case !shown && (!c.Public || c.Restricted) && !times.ShownPublic.IsZero():
		// the stretch the copy admitted addresses beyond the allowed ones ends with this step
		end := now().UTC()
		times.ExposedSeconds += int64(end.Sub(times.ShownPublic) / time.Second)
		times.ShownPublic, times.ExposedUntil = time.Time{}, end
	}
	if times == before {
		return nil
	}
	return writeState(work, timesFile, times)
}

// FileRoots are the directories besides the work directory a step's Files may lie in.
var FileRoots = []string{"/tmp"}

// writeFiles writes a step's Files, each within FileRoots or the work directory.
func writeFiles(files map[string]string, work string) error {
	for path, content := range files {
		clean := filepath.Clean(path)
		if !filepath.IsAbs(clean) || !slices.ContainsFunc(append(slices.Clone(FileRoots), work, "/work"), func(root string) bool {
			rel, err := filepath.Rel(root, clean)
			return err == nil && filepath.IsLocal(rel) && !strings.HasPrefix(rel, ".yoink")
		}) {
			return fmt.Errorf("the step's file %s lies outside /tmp and /work", path)
		}
		if strings.HasPrefix(clean, "/work/") {
			clean = filepath.Join(work, strings.TrimPrefix(clean, "/work/"))
		}
		if err := os.MkdirAll(filepath.Dir(clean), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(clean, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func runAction(ctx context.Context, plan ActionPlan, work string, stdout, stderr io.Writer, secrets []string) error {
	step, files := plan.StepPlan, plan.Files
	if m := ArgumentRunSecret(step.Exec); m != "" {
		return fmt.Errorf("the step names %s in an argument: a run secret reaches a tool only through its environment", m)
	}
	replace := false
	if plan.Action == ActionRestore && plan.Copy != nil {
		if NamesCopy(step, files) {
			// the copy's values are known once the step that makes the copy wrote its file, and read as the restore
			// steps' files stand right before this step
			c, err := readCopy(*plan.Copy, plan.CopyName, work)
			if err != nil {
				return err
			}
			if c == nil {
				return fmt.Errorf("the step names the copy before a restore step wrote %s", plan.Copy.From)
			}
			if step, err = expandCopy(step, *c); err != nil {
				return err
			}
			if files, err = expandCopyFiles(files, *c); err != nil {
				return err
			}
			if err := takeVerdict(work, plan.Step, c.ID, plan.CopyName); err != nil {
				return err
			}
		}
		// the file of the copy's state may be written again, so that a later step reads the copy as it is then; the
		// file that names the copy is written once
		if st := plan.Copy.State; st != nil && step.Stdout != "" && sameFile(step.Stdout, st.From) && !sameFile(st.From, plan.Copy.From) {
			replace = true
		}
	}
	if err := givenFiles(files); err != nil {
		return err
	}
	if err := writeFiles(files, work); err != nil {
		return err
	}
	// one time for the step, however many items it runs for
	if plan.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(plan.TimeoutSeconds)*time.Second)
		defer cancel()
	}
	opts := toolOptions{replace: replace, secrets: secrets, check: given}
	var err error
	if step.ForEach != nil {
		err = runEach(ctx, *step.ForEach, step, work, stdout, stderr, opts)
	} else if err = given(step); err == nil {
		err = runTool(ctx, step, work, stdout, stderr, opts)
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded && plan.TimeoutSeconds > 0 {
		return fmt.Errorf("%s was ended after its %d seconds", step.Exec[0], plan.TimeoutSeconds)
	}
	return err
}

// runEach runs a step once per item of its list, after every item's step passed the options' check; the first failure
// ends it. A step that writes a file writes it once, a map of each item's key to what its tool printed for the item,
// as JSON: an empty map for no item.
func runEach(ctx context.Context, f ForEach, step StepPlan, work string, stdout, stderr io.Writer, opts toolOptions) error {
	steps, keys, labels, err := eachStep(f, step, work)
	if err != nil {
		return err
	}
	for _, s := range steps {
		if opts.check != nil {
			if err := opts.check(s); err != nil {
				return err
			}
		}
	}
	if step.Stdout == "" {
		for i, s := range steps {
			if err := runRetrying(ctx, s, labels[i], work, stdout, stderr, opts); err != nil {
				return fmt.Errorf("for %s: %w", labels[i], err)
			}
		}
		return nil
	}
	name, err := workFile(step.Stdout)
	if err != nil {
		return err
	}
	scratch, err := os.MkdirTemp(work, ".each-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	outputs := map[string]json.RawMessage{}
	for i, s := range steps {
		s.Stdout = filepath.Join(filepath.Base(scratch), fmt.Sprintf("%d.json", i))
		if err := runRetrying(ctx, s, labels[i], work, stdout, stderr, toolOptions{secrets: opts.secrets, failures: opts.failures, waits: opts.waits}); err != nil {
			return fmt.Errorf("for %s: %w", labels[i], err)
		}
		raw, err := os.ReadFile(filepath.Join(work, s.Stdout))
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return fmt.Errorf("%s printed no JSON for %s", s.Exec[0], keys[i])
		}
		outputs[keys[i]] = raw
	}
	raw, err := json.Marshal(outputs)
	if err != nil {
		return err
	}
	return writeWork(work, name, raw, opts.replace)
}

// given refuses a step that still names a value nobody gave it.
func given(step StepPlan) error {
	for _, v := range append(slices.Clone(step.Exec), slices.Collect(maps.Values(step.Env))...) {
		if m := placeholder.FindString(v); m != "" {
			return fmt.Errorf("the step names %s, which it was not given", m)
		}
	}
	return nil
}

// givenFiles refuses a step whose file still names a value nobody gave it: a file holds only values of the copy,
// never a run secret or an item's field.
func givenFiles(files map[string]string) error {
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if m := placeholder.FindString(files[path]); m != "" {
			return fmt.Errorf("the step's file %s names %s, which it was not given", path, m)
		}
	}
	return nil
}

// ForEach runs a step once per item of a list in a file an earlier step of the action wrote: the list at Items of
// From (its top level when unset), the items Where and every condition of WhereAll hold for, with each item's fields as $(each.<As>.<path>). A step
// that writes a file keeps each item's output by the item's value at Key.
type ForEach struct {
	From     string      `json:"from"`
	Items    string      `json:"items,omitempty"`
	As       string      `json:"as"`
	Where    *ItemMatch  `json:"where,omitempty"`
	WhereAll []ItemMatch `json:"whereAll,omitempty"`
	Key      string      `json:"key,omitempty"`
}

// ItemMatch holds for an item whose value at Path equals Equals, when set, differs from NotEquals, when set, and
// starts with Prefix, when set.
type ItemMatch struct {
	Path      string `json:"path"`
	Equals    string `json:"equals,omitempty"`
	NotEquals string `json:"notEquals,omitempty"`
	Prefix    string `json:"prefix,omitempty"`
}

// selects reports whether an item meets Where and every condition of WhereAll.
func (f ForEach) selects(item map[string]any) bool {
	conditions := slices.Clone(f.WhereAll)
	if f.Where != nil {
		conditions = append(conditions, *f.Where)
	}
	return !slices.ContainsFunc(conditions, func(w ItemMatch) bool { return !w.holds(item) })
}

// holds reports whether an item's value at Path, its JSON text for a number or a boolean, meets the match.
func (w ItemMatch) holds(item map[string]any) bool {
	got, _ := text(item, w.Path, false)
	return (w.Equals == "" || got == w.Equals) && (w.NotEquals == "" || got != w.NotEquals) && (w.Prefix == "" || strings.HasPrefix(got, w.Prefix))
}

// eachStep is the step once per item of its list, with each item's key where the step writes a file: an empty list is
// no step, and an item that lacks a field the step names, or its key, refuses the step before any of them runs.
func eachStep(f ForEach, step StepPlan, work string) ([]StepPlan, []string, []string, error) {
	if step.Stdout != "" && f.Key == "" {
		return nil, nil, nil, errors.New("a step for each item of a list that writes a file names the key its items are kept by (forEach.key)")
	}
	doc, found, err := jsonFile(work, f.From)
	if err != nil {
		return nil, nil, nil, err
	}
	if !found {
		return nil, nil, nil, fmt.Errorf("no earlier step of the action wrote %s, whose items the step runs for", f.From)
	}
	list := doc
	if f.Items != "" {
		obj, ok := doc.(map[string]any)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%s: no object holds %s", f.From, f.Items)
		}
		list, _ = field(obj, f.Items)
	}
	items, ok := list.([]any)
	if !ok {
		return nil, nil, nil, fmt.Errorf("%s: no list of items", f.From)
	}
	pattern := regexp.MustCompile(`\$\(each\.` + regexp.QuoteMeta(f.As) + `\.([A-Za-z0-9_.-]+)\)`)
	var out []StepPlan
	var keys, labels []string
	for n, v := range items {
		item, ok := v.(map[string]any)
		if !ok {
			return nil, nil, nil, fmt.Errorf("%s: item %d is no object", f.From, n+1)
		}
		if !f.selects(item) {
			continue
		}
		var missing string
		var named []string
		expand := func(v string) string {
			return pattern.ReplaceAllStringFunc(v, func(m string) string {
				path := pattern.FindStringSubmatch(m)[1]
				got, err := text(item, path, true)
				if err != nil && missing == "" {
					missing = m
				}
				if p := path + "=" + got; !slices.Contains(named, p) {
					named = append(named, p)
				}
				return got
			})
		}
		each := StepPlan{Exec: make([]string, len(step.Exec)), Env: map[string]string{}, Stdout: step.Stdout}
		for i, arg := range step.Exec {
			each.Exec[i] = expand(arg)
		}
		for k, v := range step.Env {
			each.Env[k] = expand(v)
		}
		if missing != "" {
			return nil, nil, nil, fmt.Errorf("%s: item %d has no value for %s", f.From, n+1, missing)
		}
		if f.Key != "" {
			key, err := text(item, f.Key, true)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: item %d: %s: %w", f.From, n+1, f.Key, err)
			}
			if slices.Contains(keys, key) {
				return nil, nil, nil, fmt.Errorf("%s: two items have the key %s", f.From, key)
			}
			keys = append(keys, key)
		}
		out = append(out, each)
		labels = append(labels, fmt.Sprintf("%s %d (%s)", f.As, n+1, strings.Join(named, ", ")))
	}
	return out, keys, labels, nil
}

// sameFile reports whether two names, under /work or not, are one file of the work directory.
func sameFile(a, b string) bool {
	x, errA := workFile(a)
	y, errB := workFile(b)
	return errA == nil && errB == nil && x == y
}

// expandCopy fills a step's $(copy.id) and $(copy.outputs.<name>) from the copy; an output the copy does not hold
// (yet) refuses the step.
func expandCopy(step StepPlan, c Copy) (StepPlan, error) {
	var missing string
	expand := func(v string) string {
		return copyValue.ReplaceAllStringFunc(v, func(m string) string {
			name := copyValue.FindStringSubmatch(m)[1]
			if name == "id" {
				return c.ID
			}
			out, ok := c.Outputs[strings.TrimPrefix(name, "outputs.")]
			if !ok && missing == "" {
				missing = m
			}
			return out
		})
	}
	out := StepPlan{Stdout: step.Stdout, ForEach: step.ForEach, Exec: make([]string, len(step.Exec)), Env: map[string]string{}}
	for i, arg := range step.Exec {
		out.Exec[i] = expand(arg)
	}
	for k, v := range step.Env {
		out.Env[k] = expand(v)
	}
	if missing != "" {
		return out, fmt.Errorf("the step names %s, which the copy's state file does not hold (yet)", missing)
	}
	return out, nil
}

// expandCopyFiles fills the copy's values in a step's files as expandCopy does in its arguments.
func expandCopyFiles(files map[string]string, c Copy) (map[string]string, error) {
	if len(files) == 0 {
		return files, nil
	}
	paths := slices.Sorted(maps.Keys(files))
	contents := make([]string, len(paths))
	for i, path := range paths {
		contents[i] = files[path]
	}
	expanded, err := expandCopy(StepPlan{Exec: contents}, c)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(paths))
	for i, path := range paths {
		out[path] = expanded.Exec[i]
	}
	return out, nil
}

// inspect runs the inspect step for the step right after it: it reads, with the copy's ID, the object that ID names
// at the points' maker, and records that object for the next step only when it is this run's copy, by ID and by the
// name the coordinator gave it. The ID is the one the release names, or the one the restore steps' file of the copy
// holds.
func inspect(ctx context.Context, plan ActionPlan, work string, stderr io.Writer) error {
	m := plan.Inspect
	if m == nil || plan.Guards == "" {
		return errors.New("the inspect step names no file of the object it reads, or no step it runs for")
	}
	id := plan.CopyID
	if id == "" && plan.Copy != nil {
		c, err := readCopy(*plan.Copy, plan.CopyName, work)
		if err != nil {
			return err
		}
		if c == nil {
			return fmt.Errorf("the inspect before %s runs before a restore step wrote %s", plan.Guards, plan.Copy.From)
		}
		id = c.ID
	}
	if err := CheckCopy(Copy{ID: id, Name: plan.CopyName}, plan.CopyName); err != nil {
		return fmt.Errorf("the inspect before %s: %w", plan.Guards, err)
	}
	// what an earlier inspect left is never this one's
	file, err := workFile(m.From)
	if err != nil {
		return err
	}
	for _, name := range []string{guardFile, file} {
		if err := os.Remove(filepath.Join(work, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	step := plan.StepPlan
	step.Env = maps.Clone(step.Env)
	step.Exec = slices.Clone(step.Exec)
	for i, arg := range step.Exec {
		step.Exec[i] = strings.ReplaceAll(arg, "$(copy.id)", id)
	}
	for k, v := range step.Env {
		step.Env[k] = strings.ReplaceAll(v, "$(copy.id)", id)
	}
	if !sameFile(step.Stdout, m.From) {
		return fmt.Errorf("the inspect step writes %q, not the file %s that externalPoints.copy.inspect reads", step.Stdout, m.From)
	}
	inspectPlan := plan
	inspectPlan.Action, inspectPlan.StepPlan = ActionVerify, step // runs as a plain step: nothing of a restore's copy
	if err := runAction(ctx, inspectPlan, work, io.Discard, stderr, nil); err != nil {
		return err
	}
	doc, err := document(work, m.From)
	if err != nil {
		return err
	}
	if doc == nil {
		return fmt.Errorf("the inspect step wrote no %s", m.From)
	}
	gotID, _ := text(doc, m.ID, false)
	gotName, _ := text(doc, m.Name, false)
	if gotID != id || gotName != plan.CopyName {
		return fmt.Errorf("the object the inspect read by the copy's ID %s is %q (%q), not this run's copy %s: %s does not run", id, gotName, gotID, plan.CopyName, plan.Guards)
	}
	return writeState(work, guardFile, guardVerdict{Step: plan.Guards, ID: id, Name: plan.CopyName})
}

// takeVerdict uses up what the inspect right before a step showed: the step runs only when that inspect ran for it
// and showed the copy of this ID under this run's name.
func takeVerdict(work, step, id, name string) error {
	var v guardVerdict
	found := readOwn(work, guardFile, &v)
	if err := os.Remove(filepath.Join(work, guardFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !found || v.Step != step || v.ID != id || v.Name != name {
		return fmt.Errorf("no inspect right before %s showed this run's copy %s (%s) at the points' maker, so its tool does not start", step, name, id)
	}
	return nil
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

// readState reads what a state file says of a copy: its outputs, and whether it is still public, and restricted.
// Before a step wrote the file, and without a public condition, the copy stays public.
func readState(c *Copy, m CopyStateMapping, work string) error {
	c.Restricted = false
	for name, o := range m.FileOutputs {
		doc, found, err := jsonFile(work, o.From)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		var v string
		switch at := doc.(type) {
		case string:
			if o.Path != "" {
				return fmt.Errorf("%s: a string, which has no %s", o.From, o.Path)
			}
			v = at // the file is the value, such as a certificate a tool prints as one JSON string
		case map[string]any:
			if o.Path == "" {
				return fmt.Errorf("%s: an object, not the value itself: name its path", o.From)
			}
			if v, err = text(at, o.Path, false); err != nil {
				return fmt.Errorf("%s: %s: %w", o.From, o.Path, err)
			}
		default:
			return fmt.Errorf("%s: neither a string nor an object", o.From)
		}
		if v != "" {
			if c.Outputs == nil {
				c.Outputs = map[string]string{}
			}
			c.Outputs[name] = v
		}
	}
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
	if c.Public && m.Restricted != nil {
		c.Restricted = restricted(*m.Restricted, m.From, m.AllowedAddresses, work)
	}
	return nil
}

// restricted reports whether the copy's access list admits only addresses within the allowed ones: it is readable,
// holds at least one rule, and every rule's address or CIDR lies within one allowed CIDR. Anything else, an access
// list that is missing, empty or unreadable among it, is no restriction.
func restricted(m RestrictionMapping, stateFile string, allowed []string, work string) bool {
	from := m.From
	if from == "" {
		from = stateFile
	}
	doc, found, err := jsonFile(work, from)
	if err != nil || !found {
		return false
	}
	return withinAllowed(doc, m, allowed)
}

// withinAllowed reports whether an access list document admits only addresses within the allowed ones: it holds at
// least one rule at m.Items, and every rule's address at m.Address lies within one allowed CIDR.
func withinAllowed(doc any, m RestrictionMapping, allowed []string) bool {
	var prefixes []netip.Prefix
	for _, a := range allowed {
		if p, err := netip.ParsePrefix(a); err == nil {
			prefixes = append(prefixes, p.Masked())
		}
	}
	list := doc
	if m.Items != "" {
		obj, ok := doc.(map[string]any)
		if !ok {
			return false
		}
		list, _ = field(obj, m.Items)
	}
	rules, _ := list.([]any)
	if len(rules) == 0 || len(prefixes) == 0 {
		return false
	}
	for _, r := range rules {
		rule, ok := r.(map[string]any)
		if !ok {
			return false
		}
		address, err := text(rule, m.Address, true)
		if err != nil {
			return false
		}
		p, err := netip.ParsePrefix(address)
		if err != nil {
			ip, err := netip.ParseAddr(address)
			if err != nil {
				return false
			}
			p = netip.PrefixFrom(ip, ip.BitLen())
		}
		if !slices.ContainsFunc(prefixes, func(a netip.Prefix) bool { return a.Bits() <= p.Bits() && a.Contains(p.Addr()) }) {
			return false
		}
	}
	return true
}

// shownPublic reports whether the copy's state file, as it stands, shows the copy reachable publicly: it exists and
// its public condition holds. A copy whose state no step wrote yet counts as public but is not shown so.
func shownPublic(m CopyMapping, work string) bool {
	if m.State == nil || m.State.Public == nil {
		return false
	}
	doc, err := document(work, m.State.From)
	return err == nil && doc != nil && m.State.Public.holds(doc)
}

// holds reports whether the condition holds for a document.
func (c Condition) holds(doc map[string]any) bool {
	match := func(item map[string]any) bool {
		_, ok := field(item, c.Path)
		if c.Absent {
			return !ok
		}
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

// jsonFile is the JSON value a file of the work directory holds, whatever its kind; not found when no step wrote it.
func jsonFile(work, from string) (any, bool, error) {
	name, err := workFile(from)
	if err != nil {
		return nil, false, err
	}
	raw, err := os.ReadFile(filepath.Join(work, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, false, fmt.Errorf("%s: no JSON", from)
	}
	return doc, true, nil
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
			c.Created, c.PrivateSince, c.ShownPublic, c.ExposedSeconds, c.ExposedUntil = times.Created, times.PrivateSince, times.ShownPublic, times.ExposedSeconds, times.ExposedUntil
			if c.Public {
				c.PrivateSince = time.Time{}
			}
			if !c.Public || c.Restricted {
				c.ShownPublic = time.Time{}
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
