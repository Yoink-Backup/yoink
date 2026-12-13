package procedure

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

type resourceRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

type runtimeSelection struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

type resource[T any] struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Namespace  string `json:"namespace"`
		Name       string `json:"name"`
		UID        string `json:"uid"`
		Generation int64  `json:"generation"`
	} `json:"metadata"`
	Spec T `json:"spec"`
}

type registration struct {
	Subject   resourceRef            `json:"subjectRef"`
	Procedure resourceRef            `json:"procedureRef"`
	Inputs    map[string]resourceRef `json:"inputs"`
}
type recipe struct {
	TargetProfile   string                     `json:"targetProfileRef"`
	Subjects        []resourceRef              `json:"subjectTypes"`
	Inputs          map[string]resourceRef     `json:"inputTypes"`
	Runtime         resourceRef                `json:"runtimeRef"`
	CaptureBindings map[string]json.RawMessage `json:"captureBindings"`
	PrepareBindings map[string]json.RawMessage `json:"prepareBindings"`
	IntoBindings    map[string]json.RawMessage `json:"intoBindings"`
	RecoverBindings map[string]json.RawMessage `json:"recoverBindings"`
	Parameters      map[string][]string        `json:"parameters"`
	Artifacts       map[string]struct {
		Path       string `json:"path"`
		AllowEmpty bool   `json:"allowEmpty"`
		Directory  bool   `json:"directory"`
	} `json:"artifacts"`
	Actions api.Actions[json.RawMessage] `json:"actions"`
}
type action struct {
	Bind    string            `json:"bind"`
	Runtime *resourceRef      `json:"runtimeRef"`
	Exec    []string          `json:"exec"`
	Env     map[string]string `json:"env"`
	Stdin   *struct {
		Artifact string `json:"artifact"`
		Partial  bool   `json:"partial"`
	} `json:"stdin"`
	Stdout *struct {
		Artifact string `json:"artifact"`
		Discard  bool   `json:"discard"`
		File     string `json:"file"`
	} `json:"stdout"`
	Outputs map[string]struct {
		Type   string `json:"type"`
		File   string `json:"file"`
		Stdout bool   `json:"stdout"`
	} `json:"outputs"`
	// Resources bound the step's runtime container; unset, the coordinator's default applies.
	Resources *api.Resources `json:"resources"`
	// WritablePaths are the directories the tool writes besides /work and /tmp, each empty for the step's run.
	WritablePaths []string `json:"writablePaths"`
	// SeedFromImage are the writable directories that start as a copy of what the step's image holds there.
	SeedFromImage []string `json:"seedFromImage"`
	// Failures are the lines of the tool's standard error that mean a class of the failure catalog.
	Failures []failure.Declared `json:"failures"`
}

type fileEvidence struct {
	Bytes  *int64 `json:"bytes"`
	Digest string `json:"digest"`
}

// launch is frozen by the caller that binds the authorized runtime and target.
// Both resource documents are captured in the externally pinned bytes. No separate argv
// or file path supplied by that caller can replace the operator's selected procedure step.
type launch struct {
	RecoveryPointID string          `json:"recoveryPointID,omitempty"`
	RuntimeResource json.RawMessage `json:"runtimeResource,omitempty"`
	// ReplacedRuntime is the frozen runtime image this step runs in place of (Prepare's replacements).
	ReplacedRuntime string                  `json:"replacedRuntime,omitempty"`
	TargetProfile   json.RawMessage         `json:"targetProfile,omitempty"`
	Version         int                     `json:"version"`
	Phase           string                  `json:"phase"`
	Index           int                     `json:"stepIndex"`
	RunID           string                  `json:"runID"`
	Timeout         string                  `json:"timeout"`
	DataSet         json.RawMessage         `json:"dataSet"`
	Procedure       json.RawMessage         `json:"procedure"`
	Runtime         runtimeSelection        `json:"runtime"`
	Binding         string                  `json:"binding,omitempty"`
	InheritEnv      []string                `json:"inheritEnv,omitempty"`
	Scalars         map[string]string       `json:"scalars,omitempty"`
	Inputs          map[string]fileEvidence `json:"fileEvidence,omitempty"`
	// SecretRecipient is the age recipient a prepare step encrypts its secret outputs to: the run's own, whose
	// identity only the coordinator holds.
	SecretRecipient string `json:"secretRecipient,omitempty"`
}

// bindings are the procedure's bindings a phase's step may name: a capture's read its source as captured, a prepare's
// the store a Restore restores into, an into's the existing store it writes into; restore and verify steps bind the
// target profile's.
func (r recipe) bindings(phase string) map[string]json.RawMessage {
	switch phase {
	case "capture":
		return r.CaptureBindings
	case "prepare":
		return r.PrepareBindings
	case "into":
		return r.IntoBindings
	case "recover":
		return r.RecoverBindings
	}
	return nil
}

func (r recipe) actionAt(phase string, index int) (action, resourceRef, error) {
	steps := r.Actions[phase]
	if index < 1 || index > len(steps) {
		return action{}, resourceRef{}, errors.New("phase or step is absent from frozen procedure")
	}
	var a action
	dec := json.NewDecoder(bytes.NewReader(steps[index-1]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil || len(a.Exec) == 0 || strings.Contains(a.Exec[0], "$(") {
		return action{}, resourceRef{}, errors.New("expected a native command with a literal executable")
	}
	rt := r.Runtime
	if a.Runtime != nil {
		rt = *a.Runtime
	}
	return a, rt, nil
}

func (l launch) compile() (Step, error) {
	var ds resource[registration]
	var proc resource[recipe]
	if json.Unmarshal(l.DataSet, &ds) != nil || json.Unmarshal(l.Procedure, &proc) != nil {
		return Step{}, errors.New("invalid frozen resource")
	}
	if ds.Kind != "DataSet" || !api.FrozenAPIVersion(ds.APIVersion) || !api.FrozenAPIVersion(proc.APIVersion) || ds.Metadata.Name == "" || ds.Metadata.Namespace == "" || proc.Metadata.Name == "" ||
		proc.Kind != ds.Spec.Procedure.Kind || proc.Metadata.Name != ds.Spec.Procedure.Name {
		return Step{}, errors.New("procedure does not match the frozen DataSet registration")
	}
	if !(proc.Kind == "BackupProcedure" && proc.Metadata.Namespace == ds.Metadata.Namespace || proc.Kind == "ClusterBackupProcedure" && proc.Metadata.Namespace == "") {
		return Step{}, errors.New("invalid procedure scope")
	}
	accepts := false
	for _, s := range proc.Spec.Subjects {
		if matchesType(ds.Spec.Subject, s) {
			accepts = true
			break
		}
	}
	if !accepts || len(ds.Spec.Inputs) != len(proc.Spec.Inputs) {
		return Step{}, errors.New("subject or inputs do not match procedure")
	}
	for name, ref := range proc.Spec.Inputs {
		if !matchesType(ds.Spec.Inputs[name], ref) {
			return Step{}, errors.New("invalid registered input type")
		}
	}
	a, rt, err := proc.Spec.actionAt(l.Phase, l.Index)
	if err != nil {
		return Step{}, err
	}
	if rt.Kind != l.Runtime.Kind || rt.Name == "" || rt.Name != l.Runtime.Name || rt.Kind != "BackupRuntime" && rt.Kind != "ClusterBackupRuntime" {
		return Step{}, errors.New("selected runtime differs from the procedure")
	}
	granted := l.Phase == "capture" || l.Phase == "prepare" || l.Phase == "into" || l.Phase == "recover"
	if a.Bind != l.Binding || (a.Bind == "" && len(l.InheritEnv) > 0) || (granted && a.Bind != "" && proc.Spec.bindings(l.Phase)[a.Bind] == nil) {
		return Step{}, errors.New("selected binding differs from the procedure")
	}
	if (l.SecretRecipient != "") != (l.Phase == "prepare") {
		return Step{}, errors.New("a prepare step, and only one, encrypts its secrets to the run's recipient")
	}
	if err := l.validateAssets(ds.Metadata.Namespace, proc.Kind, proc.Spec.TargetProfile); err != nil {
		return Step{}, err
	}
	s := Step{
		Version: l.Version, RunID: l.RunID, Index: l.Index, Phase: l.Phase, Timeout: l.Timeout, RecoveryPointID: l.RecoveryPointID,
		DataSetNamespace: ds.Metadata.Namespace, DataSetName: ds.Metadata.Name,
		DataSetUID: ds.Metadata.UID, DataSetGeneration: ds.Metadata.Generation,
		ProcedureUID: proc.Metadata.UID, ProcedureGeneration: proc.Metadata.Generation,
		RuntimeDigest: l.Runtime.Digest, InheritEnv: l.InheritEnv, SecretRecipient: l.SecretRecipient, Binding: a.Bind,
	}
	if a.Resources != nil {
		if _, err := a.Resources.Requirements(); err != nil {
			return Step{}, fmt.Errorf("the step's resources: %w", err)
		}
		s.Resources = a.Resources
	}
	if err := checkWritablePaths(a.WritablePaths); err != nil {
		return Step{}, err
	}
	s.WritablePaths = a.WritablePaths
	if err := checkSeeds(a.SeedFromImage, a.WritablePaths); err != nil {
		return Step{}, err
	}
	s.SeedFromImage = a.SeedFromImage
	if len(l.RuntimeResource) != 0 {
		var rt resource[additions]
		if err := json.Unmarshal(l.RuntimeResource, &rt); err != nil {
			return Step{}, errors.New("invalid frozen runtime additions")
		}
		if s.Files, err = rt.Spec.compile(a.WritablePaths); err != nil {
			return Step{}, err
		}
		if s.User, err = rt.Spec.user(); err != nil {
			return Step{}, err
		}
		if s.Capabilities, err = rt.Spec.capabilities(); err != nil {
			return Step{}, err
		}
	}
	if err := failure.CheckDeclared(a.Failures); err != nil {
		return Step{}, err
	}
	s.Failures = a.Failures
	if l.Version == 2 && granted && a.Bind != "" {
		if err := json.Unmarshal(proc.Spec.bindings(l.Phase)[a.Bind], &s.Grant); err != nil {
			return Step{}, err
		}
		g := s.Grant
		input, usesInput := strings.CutPrefix(g.From, "inputs.")
		// a prepare step reads the store as it is now, never an input as it was captured; an into step writes into its
		// target alone, and only it does
		if (g.From == "target") != (l.Phase == "into") {
			return Step{}, errors.New("an into step, and only one, binds its target")
		}
		if g.GrantRef == "" || g.ConfigRef == "" || (g.From != "subjectRef" && g.From != "target" && (l.Phase == "prepare" || !usesInput || ds.Spec.Inputs[input].Name == "")) {
			return Step{}, errors.New("a binding must name a registered source, grant and configuration")
		}
	}
	if err := s.compileCommand(a, proc.Spec, l.Scalars); err != nil {
		return Step{}, err
	}
	if err := l.compileStreams(&s, a, proc.Spec); err != nil {
		return Step{}, err
	}
	return s, nil
}

// reservedPaths are the step runner's own directories, where no tool's writable directory goes.
var reservedPaths = []string{"/point", "/work", "/tmp", "/tools", "/yoink", api.JobDir, "/bindings"}

// checkWritablePaths admits at most 8 distinct absolute, clean directories outside the step runner's.
func checkWritablePaths(paths []string) error {
	if len(paths) > 8 {
		return errors.New("a step writes at most 8 directories of its own")
	}
	seen := map[string]bool{}
	for _, p := range paths {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" || seen[p] {
			return fmt.Errorf("writable path %q is no distinct absolute directory", p)
		}
		for _, r := range reservedPaths {
			if p == r || strings.HasPrefix(p, r+"/") {
				return fmt.Errorf("writable path %q is the step runner's", p)
			}
		}
		seen[p] = true
	}
	return nil
}

// checkSeeds admits as seeded directories only distinct ones of the step's writable directories.
func checkSeeds(seeds, writable []string) error {
	seen := map[string]bool{}
	for _, p := range seeds {
		if seen[p] || !slices.Contains(writable, p) {
			return fmt.Errorf("seeded directory %q is no distinct writable path of the step", p)
		}
		seen[p] = true
	}
	return nil
}

const expandedLimit = 1 << 20

func (s *Step) compileCommand(a action, spec recipe, supplied map[string]string) error {
	scalars := make(map[string]string)
	// Only expose named inputs and capture outputs from this registration. The
	// launcher resolves target fields against the authorized recovery target.
	for key, v := range supplied {
		scope := strings.Split(key, ".")
		if len(scope) < 2 {
			continue
		}
		switch scope[0] {
		case "target":
			// a target exists for restore and verify steps only: a prepare step runs before it starts
			if api.TargetPhase(s.Phase) {
				scalars[key] = v
			}
		case "inputs":
			if _, ok := spec.Inputs[scope[1]]; ok {
				scalars[key] = v
			}
		case "restore":
			// the Restore an into step runs for, by the namespace and name a Restore made anew keeps, and whether it
			// replaces what its store holds
			if s.Phase == "into" && (key == "restore.namespace" || key == "restore.name" || key == "restore.replace") {
				scalars[key] = v
			}
		case "chain":
			// where the newest point of a chained data set ends, which a delta's capture starts at
			if s.Phase == "capture" && key == "chain.previousTo" {
				scalars[key] = v
			}
		}
	}
	for i, raw := range spec.Actions["capture"] {
		if s.Phase == "capture" && i+1 >= s.Index {
			break
		}
		var capture struct{ Outputs map[string]json.RawMessage }
		if err := json.Unmarshal(raw, &capture); err != nil {
			return errors.New("invalid capture outputs")
		}
		for name := range capture.Outputs {
			key := "point.outputs." + name
			if v, ok := supplied[key]; ok {
				scalars[key] = v
			}
		}
	}
	s.Env = make(map[string]string, len(a.Env))
	budget := expandedLimit
	add := func(values ...string) error {
		if len(s.Argv)+len(values) > 256 {
			return errors.New("expanded command exceeds argument limit")
		}
		for _, value := range values {
			budget -= len(value) + 1
			if budget < 0 {
				return errors.New("expanded command exceeds byte limit")
			}
		}
		s.Argv = append(s.Argv, values...)
		return nil
	}
	for _, arg := range a.Exec {
		if m := listArgument.FindStringSubmatch(arg); m != nil {
			values, ok := spec.Parameters[m[1]]
			if !ok {
				return errors.New("unknown procedure list parameter")
			}
			if err := add(values...); err != nil {
				return err
			}
		} else {
			value, err := expand(arg, scalars)
			if err != nil {
				return err
			}
			if err := add(value); err != nil {
				return err
			}
		}
	}
	for k, v := range a.Env {
		value, err := expand(v, scalars)
		if err != nil {
			return err
		}
		budget -= len(k) + len(value) + 2
		if budget < 0 {
			return errors.New("expanded environment exceeds byte limit")
		}
		s.Env[k] = value
	}
	return nil
}

func (l launch) compileStreams(s *Step, a action, spec recipe) error {
	if l.Phase == "prepare" && (a.Stdin != nil || a.Stdout != nil) {
		return errors.New("a prepare step has no streams: it never sees the point")
	}
	if a.Stdin != nil && l.Phase == "capture" {
		return errors.New("a capture step reads no artifact: the steps after the capture read them")
	}
	if a.Stdin != nil {
		artifact := spec.Artifacts[a.Stdin.Artifact]
		e := l.Inputs[a.Stdin.Artifact]
		if !pointPath.MatchString(artifact.Path) || e.Bytes == nil {
			return errors.New("stdin lacks declared file or pinned evidence")
		}
		s.Stdin = &Input{Path: artifact.Path, Bytes: *e.Bytes, Digest: e.Digest, Directory: artifact.Directory}
		s.StdinPartial = a.Stdin.Partial
	}
	if a.Stdout != nil {
		destinations := 0
		for _, set := range []bool{a.Stdout.Discard, a.Stdout.Artifact != "", a.Stdout.File != ""} {
			if set {
				destinations++
			}
		}
		if destinations != 1 {
			return errors.New("expected a single stdout destination")
		}
		if a.Stdout.File != "" {
			if !workPath.MatchString(a.Stdout.File) {
				return errors.New("stdout names no file of /work")
			}
			s.StdoutFile = a.Stdout.File
		} else if !a.Stdout.Discard {
			art := spec.Artifacts[a.Stdout.Artifact]
			if !pointPath.MatchString(art.Path) {
				return errors.New("stdout refers to an invalid file")
			}
			s.Stdout = art.Path
			s.AllowEmpty = art.AllowEmpty
			s.StdoutDirectory = art.Directory
		}
	}
	// a capture step's outputs are scalars of the point; an into step's what it checked, which the Restore records; a
	// prepare step's are secrets for the target alone
	for k, v := range a.Outputs {
		if v.Stdout {
			// a prepare step's secret output can be its program's standard output, once
			if v.Type != "secret" || l.Phase != "prepare" || v.File != "" || s.StdoutSecret != "" {
				return errors.New("only one secret output of a prepare step is its standard output, and it names no file")
			}
			s.StdoutSecret = k
			continue
		}
		switch {
		case v.Type == "string" && (l.Phase == "capture" || l.Phase == "into" || l.Phase == "recover" || l.Phase == "restore" || l.Phase == "verify"):
			if s.Outputs == nil {
				s.Outputs = map[string]string{}
			}
			s.Outputs[k] = v.File
		case v.Type == "secret" && l.Phase == "prepare":
			if s.SecretOutputs == nil {
				s.SecretOutputs = map[string]string{}
			}
			s.SecretOutputs[k] = v.File
		default:
			return fmt.Errorf("a %s step has no %s output", l.Phase, v.Type)
		}
	}
	return nil
}

func matchesType(ref, accepted resourceRef) bool {
	return ref.Name != "" && ref.APIVersion != "" && ref.APIVersion == accepted.APIVersion && ref.Kind != "" && ref.Kind == accepted.Kind
}

var listArgument = regexp.MustCompile(`^\$\(parameters\.([A-Za-z][A-Za-z0-9_-]*)\[\*\]\)$`)
var scalarPath = regexp.MustCompile(`^(chain\.previousTo|restore\.(?:namespace|name|replace)|point\.outputs\.[A-Za-z][A-Za-z0-9_-]*|inputs\.[A-Za-z][A-Za-z0-9_-]*\.[A-Za-z][A-Za-z0-9_-]*|target(\.[A-Za-z][A-Za-z0-9_-]*)+)$`)

func expand(value string, scalars map[string]string) (string, error) {
	var out strings.Builder
	for {
		prefix, tail, found := strings.Cut(value, "$(")
		out.WriteString(prefix)
		if !found {
			return out.String(), nil
		}
		key, rest, closed := strings.Cut(tail, ")")
		// a variable of the step's own environment stays for the runner, which substitutes it when the program starts
		if name, isEnv := strings.CutPrefix(key, "env."); closed && isEnv && envName.MatchString(name) {
			out.WriteString("$(" + key + ")")
			value = rest
			continue
		}
		replacement, ok := scalars[key]
		if !closed || !scalarPath.MatchString(key) || !ok {
			return "", errors.New("invalid or unbound procedure scalar")
		}
		out.WriteString(replacement)
		value = rest
		if out.Len() > 1<<20 {
			return "", errors.New("expanded value exceeds size limit")
		}
	}
}

const maxDocument = 1 << 20

func compileDocument(raw []byte, pin string) (Step, error) {
	if len(raw) > maxDocument || pin != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		return Step{}, errors.New("frozen step digest or size mismatch")
	}
	var l launch
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil || dec.Decode(new(any)) != io.EOF {
		return Step{}, errors.New("invalid frozen step document")
	}
	return l.compile()
}

// Inspect validates a frozen step without running it or resolving environment credentials.
func Inspect(raw []byte, pin string) (Step, error) {
	s, err := compileDocument(raw, pin)
	if err != nil {
		return Step{}, err
	}
	_, err = s.validate()
	return s, err
}
