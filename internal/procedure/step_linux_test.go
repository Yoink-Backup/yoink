package procedure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"filippo.io/age"

	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/stream"
)

func TestFrozenStepCaptureAndRestore(t *testing.T) {
	point, work, attempt := t.TempDir(), t.TempDir(), t.TempDir()
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("YOINK_TEST_SECRET", "must not reach command")
	plan := Step{RunID: "test-run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc", RuntimeDigest: digest([]byte("runtime")), Phase: "capture", Timeout: "10s", Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "output", "literal $(hello); >x"}, Env: map[string]string{"YOINK_FIXTURE": "yes"}, Stdout: "/point/dump"}
	run := func(s Step, a string) error {
		return runStep(t.Context(), s, digest([]byte("test-step")), points(t, point), work, a)
	}
	if err := run(plan, attempt); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(point, "dump"))
	if err != nil || string(b) != "literal $(hello); >x" {
		t.Fatalf("%q %v", b, err)
	}
	if err := run(plan, attempt); err == nil {
		t.Fatal("ran the same attempt twice")
	}
	plan.Phase = "restore"
	plan.Stdout = ""
	plan.Stdin = &Input{Path: "/point/dump", Bytes: int64(len(b)), Digest: digest(b)}
	plan.Argv = append(plan.Argv[:3], "input")
	if err := run(plan, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	plan.Stdin.Digest = digest([]byte("other"))
	if err := run(plan, t.TempDir()); err == nil {
		t.Fatal("accepted changed input")
	}
}

func TestFixtureTool(t *testing.T) {
	if os.Getenv("YOINK_FIXTURE") != "yes" {
		return
	}
	if os.Getenv("YOINK_TEST_SECRET") != "" {
		os.Exit(15)
	}
	switch os.Args[3] {
	case "output":
		fmt.Print(os.Args[4])
	case "input":
		b, _ := os.ReadFile("/dev/stdin")
		if string(b) != "literal $(hello); >x" {
			os.Exit(14)
		}
	case "scalar":
		if err := os.WriteFile("native-id", []byte("native-123\n"), 0600); err != nil {
			os.Exit(16)
		}
	case "seal-key":
		if err := os.WriteFile("seal-key", []byte("0123456789abcdef0123456789abcdef0123456789ab"), 0600); err != nil {
			os.Exit(16)
		}
	case "slow":
		time.Sleep(30 * time.Second)
	case "bulk":
		// two MiB at once, then the program ends
		if _, err := os.Stdout.Write(bytes.Repeat([]byte("x"), 2<<20)); err != nil {
			os.Exit(17)
		}
	case "flood":
		// more than any test's stream server takes
		zero := make([]byte, 1<<20)
		for range 4096 {
			if _, err := os.Stdout.Write(zero); err != nil {
				os.Exit(17)
			}
		}
	case "drain-act":
		// reads its input to its end, then acts on it
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			os.Exit(18)
		}
		if err := os.WriteFile("acted", nil, 0o600); err != nil {
			os.Exit(16)
		}
	case "pipe-buffer":
		// the pipe of its standard input or output (os.Args[4]) holds a repository chunk, about 1 MiB
		fd := os.Stdin.Fd()
		if os.Args[4] == "stdout" {
			fd = os.Stdout.Fd()
		}
		size, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, fGetPipeSize, 0)
		if errno != 0 || size < stream.PipeBuffer {
			fmt.Fprintf(os.Stderr, "the %s pipe holds %d bytes\n", os.Args[4], size)
			os.Exit(19)
		}
		if os.Args[4] == "stdin" {
			_, _ = io.Copy(io.Discard, os.Stdin)
		} else {
			fmt.Print("x")
		}
	case "fail":
		fmt.Print("partial")
		os.Exit(12)
	case "refused":
		fmt.Fprintln(os.Stderr, "connecting to the server")
		fmt.Fprintln(os.Stderr, `psql: error: FATAL:  password authentication failed for user "backup"`)
		os.Exit(2)
	default:
		os.Exit(13)
	}
	os.Exit(0)
}

func TestInvalidAndFailedStepsDoNotPublish(t *testing.T) {
	point, work := t.TempDir(), t.TempDir()
	exe, _ := os.Executable()
	plan := Step{RunID: "test-run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc", RuntimeDigest: digest([]byte("rt")), Phase: "capture", Timeout: "5s", Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "fail"}, Env: map[string]string{"YOINK_FIXTURE": "yes"}, Stdout: "/point/dump"}
	run := func(p Step, attempt string) error {
		return runStep(t.Context(), p, digest([]byte("fixture")), points(t, point), work, attempt)
	}
	for _, change := range []func(*Step){func(p *Step) { p.DataSetUID = "" }, func(p *Step) { p.Phase = "verify" }, func(p *Step) { p.Stdout = "/point/../other" }, func(p *Step) { p.RuntimeDigest = "tag" }} {
		bad := plan
		change(&bad)
		a := t.TempDir()
		if err := run(bad, a); err == nil {
			t.Fatal("invalid step accepted")
		}
		if files, _ := os.ReadDir(a); len(files) != 0 {
			t.Fatal("invalid step acquired attempt")
		}
	}
	a := t.TempDir()
	if err := Execute(t.Context(), []byte("{}"), digest(nil), points(t, point), work, a); err == nil {
		t.Fatal("accepted wrong plan pin")
	}
	if err := run(plan, a); err == nil || strings.Contains(err.Error(), "partial") {
		t.Fatalf("native failure: %v", err)
	}
	// what the program wrote before it failed went to the seal, which seals no step without a result
	if _, err := os.Stat(filepath.Join(a, "result.json")); !os.IsNotExist(err) {
		t.Fatal("failed step produced a successful result")
	}
}

func TestCaptureOutputsAndTimedOutAttempt(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	point, work, attempt := t.TempDir(), t.TempDir(), t.TempDir()
	s := Step{
		Version: 1, RunID: "run", Index: 1, DataSetUID: "ds", DataSetGeneration: 1,
		ProcedureUID: "proc", ProcedureGeneration: 1, RuntimeDigest: digest(nil),
		Phase: "capture", Timeout: "10s", Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "scalar"},
		Env: map[string]string{"YOINK_FIXTURE": "yes"}, Outputs: map[string]string{"id": "/work/native-id"},
	}
	if err := runStep(t.Context(), s, digest(nil), points(t, point), work, attempt); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil || !strings.Contains(string(b), `"outputs":{"id":"native-123"}`) {
		t.Fatalf("capture result: %q, %v", b, err)
	}
	s.Argv[3], s.Timeout = "slow", "100ms"
	a := t.TempDir()
	if err := runStep(t.Context(), s, digest(nil), points(t, point), work, a); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout: %v", err)
	}
	if err := runStep(t.Context(), s, digest(nil), points(t, point), work, a); !errors.Is(err, os.ErrExist) {
		t.Fatalf("replay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a, "result.json")); !os.IsNotExist(err) {
		t.Fatal("timed out attempt reported success")
	}
}

// A failed step says what kind of failure it was: its program's error, its deadline, or data that is not what its
// record says.
func TestAFailedStepIsClassed(t *testing.T) {
	exe, _ := os.Executable()
	base := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "restore", Timeout: "5s", Env: map[string]string{"YOINK_FIXTURE": "yes"}}
	run := func(s Step) error {
		point := t.TempDir()
		if err := os.WriteFile(filepath.Join(point, "dump"), []byte("literal $(hello); >x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return runStep(t.Context(), s, digest([]byte("fixture")), points(t, point), t.TempDir(), t.TempDir())
	}
	tool := base
	tool.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "fail"}
	slow := tool
	slow.Argv, slow.Timeout = []string{exe, "-test.run=^TestFixtureTool$", "--", "slow"}, "100ms"
	changed := tool
	changed.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "input"}
	changed.Stdin = &Input{Path: "/point/dump", Bytes: 20, Digest: digest([]byte("other"))}
	invalid := tool
	invalid.DataSetUID = ""
	// a program that never started did not fail: the platform could not run it
	missing := tool
	missing.Argv = []string{"/nonexistent/tool"}
	for name, c := range map[string]struct {
		step Step
		want failure.Class
	}{
		"exit": {tool, failure.ToolFailed}, "deadline": {slow, failure.Timeout}, "changed input": {changed, failure.VerifyMismatch},
		"invalid": {invalid, failure.PlatformError}, "not started": {missing, failure.PlatformError},
	} {
		if err := run(c.step); failure.ClassOf(err) != c.want {
			t.Errorf("%s: %v (%q, want %s)", name, err, failure.ClassOf(err), c.want)
		}
	}
}

// A program that exits without reading all of its input failed itself: the input matched its record before it started.
func TestAProgramThatLeavesItsInputUnreadFailedItself(t *testing.T) {
	exe, _ := os.Executable()
	point := t.TempDir()
	input := []byte(strings.Repeat("x", 4<<20)) // more than a pipe holds, so the unread rest cannot be written ahead
	if err := os.WriteFile(filepath.Join(point, "dump"), input, 0o600); err != nil {
		t.Fatal(err)
	}
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "restore", Timeout: "5s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv:  []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "ignores its input"},
		Stdin: &Input{Path: "/point/dump", Bytes: int64(len(input)), Digest: digest(input)}}
	err := runStep(t.Context(), s, digest([]byte("fixture")), points(t, point), t.TempDir(), t.TempDir())
	if failure.ClassOf(err) != failure.ToolFailed {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
}

// A step whose stdin is partial may end before it read all of its input, as a tool that reads an archive's table of
// contents does: the input was checked whole before it started.
func TestAPartialReaderMayLeaveItsInputUnread(t *testing.T) {
	exe, _ := os.Executable()
	point := t.TempDir()
	input := []byte(strings.Repeat("x", 4<<20))
	if err := os.WriteFile(filepath.Join(point, "dump"), input, 0o600); err != nil {
		t.Fatal(err)
	}
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "verify", Timeout: "5s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv:  []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "ignores its input"},
		Stdin: &Input{Path: "/point/dump", Bytes: int64(len(input)), Digest: digest(input)}, StdinPartial: true}
	if err := runStep(t.Context(), s, digest([]byte("fixture")), points(t, point), t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s.Stdin = nil
	if err := runStep(t.Context(), s, digest([]byte("fixture")), points(t, point), t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("a partial stdin without stdin ran")
	}
}

// A failed program's standard error decides its class where its procedure declared the line; any other failure of the
// program is ToolFailed.
func TestAProgramsDeclaredMessageClassesItsFailure(t *testing.T) {
	exe, _ := os.Executable()
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "restore", Timeout: "5s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv:     []string{exe, "-test.run=^TestFixtureTool$", "--", "refused"},
		Failures: []failure.Declared{{Class: "SourceUnreachable", Pattern: "could not connect"}, {Class: "AuthenticationFailed", Pattern: `password authentication failed`}}}
	run := func(s Step) error {
		return runStep(t.Context(), s, digest([]byte("fixture")), points(t, t.TempDir()), t.TempDir(), t.TempDir())
	}
	if err := run(s); failure.ClassOf(err) != failure.AuthenticationFailed {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
	s.Failures = s.Failures[:1]
	if err := run(s); failure.ClassOf(err) != failure.ToolFailed {
		t.Fatalf("an undeclared message: %v (%q)", err, failure.ClassOf(err))
	}
}

// A program's standard error goes to the step container's own, where those who may read the namespace's Pod logs read
// it and the coordinator keeps a copy in the archive API; its standard output never does.
func TestAProgramsStandardErrorReachesTheContainersAndItsOutputDoesNot(t *testing.T) {
	var stderr bytes.Buffer
	toolStderr = &stderr
	t.Cleanup(func() { toolStderr = os.Stderr })
	exe, _ := os.Executable()
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "capture", Timeout: "5s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "refused"}}
	_ = runStep(t.Context(), s, digest([]byte("fixture")), points(t, t.TempDir()), t.TempDir(), t.TempDir())
	if !strings.Contains(stderr.String(), "password authentication failed") {
		t.Fatalf("the program's standard error did not reach the container's: %q", stderr.String())
	}
	stderr.Reset()
	s.Argv, s.Stdout = []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "backup-bytes"}, "/point/dump"
	if err := runStep(t.Context(), s, digest([]byte("fixture")), points(t, t.TempDir()), t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "backup-bytes") {
		t.Fatal("a program's standard output reached the container's log")
	}
}

// A prepare step's secret output never leaves its container in clear: the runner encrypts each output file to the
// run's recipient, which only the coordinator can open, and the result holds the ciphertext alone.
func TestAPrepareStepsSecretOutputLeavesEncryptedToTheCoordinator(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	s := Step{
		Version: 2, RunID: "run", Index: 1, DataSetUID: "ds", DataSetGeneration: 1,
		ProcedureUID: "proc", ProcedureGeneration: 1, RuntimeDigest: digest(nil),
		Phase: "prepare", Timeout: "10s", Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "seal-key"},
		Env: map[string]string{"YOINK_FIXTURE": "yes"}, SecretOutputs: map[string]string{"sealKey": "/work/seal-key"},
		SecretRecipient: identity.Recipient().String(),
	}
	attempt := t.TempDir()
	if err := runStep(t.Context(), s, digest(nil), points(t, t.TempDir()), t.TempDir(), attempt); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("0123456789abcdef")) {
		t.Fatal("the result holds the secret in clear")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	plain, err := OpenSecret(r.Secrets["sealKey"], identity)
	if err != nil || string(plain) != "0123456789abcdef0123456789abcdef0123456789ab" {
		t.Fatalf("the coordinator opened %q, %v", plain, err)
	}
	// without a recipient, or with streams of the point, a prepare step does not run
	for name, change := range map[string]func(*Step){
		"no recipient":               func(s *Step) { s.SecretRecipient = "" },
		"a bad recipient":            func(s *Step) { s.SecretRecipient = "age1nope" },
		"stdin":                      func(s *Step) { s.Stdin = &Input{Path: "/point/x", Bytes: 1, Digest: digest([]byte("x"))} },
		"stdout":                     func(s *Step) { s.Stdout = "/point/x" },
		"a string output":            func(s *Step) { s.Outputs = map[string]string{"id": "/work/id"} },
		"a secret output of capture": func(s *Step) { s.Phase = "capture" },
	} {
		bad := s
		change(&bad)
		if err := runStep(t.Context(), bad, digest(nil), points(t, t.TempDir()), t.TempDir(), t.TempDir()); err == nil {
			t.Fatalf("%s: ran", name)
		}
	}
}

// A prepare step's secret output can be its program's standard output, for a tool that prints key material and writes
// no file (a CLI-only image without a shell): the runner keeps the output in memory, encrypts it to the run's recipient
// like a file output, never writes it to /work and never records its digest.
func TestAPrepareStepsStandardOutputIsASecretOutput(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	s := Step{
		Version: 2, RunID: "run", Index: 1, DataSetUID: "ds", DataSetGeneration: 1,
		ProcedureUID: "proc", ProcedureGeneration: 1, RuntimeDigest: digest(nil),
		Phase: "prepare", Timeout: "10s", Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "output", "key-material\n"},
		Env: map[string]string{"YOINK_FIXTURE": "yes"}, StdoutSecret: "sealKey",
		SecretRecipient: identity.Recipient().String(),
	}
	work, attempt := t.TempDir(), t.TempDir()
	if err := runStep(t.Context(), s, digest(nil), points(t, t.TempDir()), work, attempt); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("key-material")) {
		t.Fatal("the result holds the secret in clear")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	if r.Stdout != nil {
		t.Fatalf("the result records the secret's evidence: %+v", r.Stdout)
	}
	plain, err := OpenSecret(r.Secrets["sealKey"], identity)
	if err != nil || string(plain) != "key-material\n" {
		t.Fatalf("the coordinator opened %q, %v", plain, err)
	}
	if entries, _ := os.ReadDir(work); len(entries) != 0 {
		t.Fatalf("the secret reached /work: %v", entries)
	}
	for name, change := range map[string]func(*Step){
		"an empty output": func(s *Step) { s.Argv = []string{tool, "-test.run=^TestFixtureTool$", "--", "output", ""} },
		"an output over the bound": func(s *Step) {
			s.Argv = []string{tool, "-test.run=^TestFixtureTool$", "--", "output", strings.Repeat("k", maxSecret+1)}
		},
		"a capture step":              func(s *Step) { s.Phase, s.SecretRecipient = "capture", "" },
		"a name its files use too":    func(s *Step) { s.SecretOutputs = map[string]string{"sealKey": "/work/seal-key"} },
		"stdout to the point as well": func(s *Step) { s.Stdout = "/point/x" },
	} {
		bad := s
		change(&bad)
		if err := runStep(t.Context(), bad, digest(nil), points(t, t.TempDir()), t.TempDir(), t.TempDir()); err == nil {
			t.Fatalf("%s: ran", name)
		}
	}
}

// A step's argument can name a variable of its own environment, $(env.NAME), which the runner substitutes when it
// starts the program: a value its binding gives it (a key's ID, say) reaches a tool that takes it only as an argument
// and cannot read it from the environment, without a shell. A name the step's environment lacks runs nothing.
func TestAStepsArgumentNamesAVariableOfItsEnvironment(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KEY_ID", "key-1")
	s := Step{
		Version: 2, RunID: "run", Index: 1, DataSetUID: "ds", DataSetGeneration: 1,
		ProcedureUID: "proc", ProcedureGeneration: 1, RuntimeDigest: digest(nil),
		Phase: "prepare", Timeout: "10s", Argv: []string{tool, "-test.run=^TestFixtureTool$", "--", "output", "id=$(env.KEY_ID) in $(env.REGION)"},
		Env: map[string]string{"YOINK_FIXTURE": "yes", "REGION": "region-a"}, InheritEnv: []string{"KEY_ID"}, StdoutSecret: "printed",
		SecretRecipient: identity.Recipient().String(),
	}
	attempt := t.TempDir()
	if err := runStep(t.Context(), s, digest(nil), points(t, t.TempDir()), t.TempDir(), attempt); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	plain, err := OpenSecret(r.Secrets["printed"], identity)
	if err != nil || string(plain) != "id=key-1 in region-a" {
		t.Fatalf("the program printed %q, %v", plain, err)
	}
	for name, argument := range map[string]string{
		"an unknown variable":  "$(env.MISSING)",
		"an unclosed variable": "$(env.KEY_ID",
		"an invalid name":      "$(env.1KEY)",
	} {
		bad := s
		bad.Argv = []string{tool, "-test.run=^TestFixtureTool$", "--", "output", argument}
		if err := runStep(t.Context(), bad, digest(nil), points(t, t.TempDir()), t.TempDir(), t.TempDir()); err == nil {
			t.Fatalf("%s: ran", name)
		}
	}
	// the program's name, which the step's log records, names no variable
	bad := s
	bad.Argv = append([]string{"$(env.KEY_ID)"}, s.Argv[1:]...)
	if err := runStep(t.Context(), bad, digest(nil), points(t, t.TempDir()), t.TempDir(), t.TempDir()); err == nil {
		t.Fatal("a program named by a variable ran")
	}
}

// A step of any phase but prepare may write its standard output to a file of /work, which later steps of its run read:
// the file appears whole only after the program succeeds, never beside an earlier one of the same name, and never when
// the program fails.
func TestAStepWritesItsStandardOutputToAWorkFile(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"capture", "restore", "verify", "into"} {
		t.Run(phase, func(t *testing.T) {
			point, work := t.TempDir(), t.TempDir()
			plan := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
				RuntimeDigest: digest([]byte("runtime")), Phase: phase, Timeout: "10s", StdoutFile: "/work/lists/target.list",
				Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "the listing"}, Env: map[string]string{"YOINK_FIXTURE": "yes"}}
			if phase == "into" {
				plan.Version, plan.RecoveryPointID = 2, digest([]byte("point"))
			}
			if err := os.Mkdir(filepath.Join(work, "lists"), 0o700); err != nil {
				t.Fatal(err)
			}
			plan.Outputs = map[string]string{"listing": plan.StdoutFile}
			attempt := t.TempDir()
			if err := runStep(t.Context(), plan, digest([]byte("step")), points(t, point), work, attempt); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
			if err != nil {
				t.Fatal(err)
			}
			var r result
			if err := json.Unmarshal(raw, &r); err != nil || r.Outputs["listing"] != "the listing" {
				t.Fatalf("scalar output: %v, %v", r.Outputs, err)
			}
			if plan.Outputs["listing"] != plan.StdoutFile {
				t.Fatal("the runner changed the plan")
			}
			if b, err := os.ReadFile(filepath.Join(work, "lists", "target.list")); err != nil || string(b) != "the listing" {
				t.Fatalf("%q %v", b, err)
			}
			if entries, _ := os.ReadDir(filepath.Join(work, "lists")); len(entries) != 1 {
				t.Fatalf("a temporary file stayed: %v", entries)
			}
			invalid := plan
			invalid.StdoutFile = "/work/invalid"
			invalid.Outputs = map[string]string{"listing": invalid.StdoutFile}
			invalid.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "two\nlines"}
			if err := runStep(t.Context(), invalid, digest(nil), points(t, point), work, t.TempDir()); err == nil {
				t.Fatal("accepted a multiline scalar")
			}
			if _, err := os.Lstat(filepath.Join(work, "invalid")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("published invalid output: %v", err)
			}
			// an existing file is never replaced
			if err := runStep(t.Context(), plan, digest([]byte("step")), points(t, point), work, t.TempDir()); err == nil {
				t.Fatal("replaced an existing work file")
			}
			// a failed program leaves no file
			failed := plan
			failed.StdoutFile = "/work/failed"
			failed.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "fail"}
			if err := runStep(t.Context(), failed, digest([]byte("step")), points(t, point), work, t.TempDir()); err == nil {
				t.Fatal("a failing program succeeded")
			}
			if _, err := os.Lstat(filepath.Join(work, "failed")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a failed program left its output: %v", err)
			}
		})
	}
	// a work file is no point file, and a prepare step has no streams
	for name, change := range map[string]func(*Step){
		"point path":    func(s *Step) { s.StdoutFile = "/point/dump" },
		"escaping path": func(s *Step) { s.StdoutFile = "/work/../point/dump" },
		"both outputs":  func(s *Step) { s.Stdout = "/point/dump" },
		"prepare step":  func(s *Step) { s.Phase = "prepare" },
		"allow empty":   func(s *Step) { s.AllowEmpty = true },
	} {
		s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
			RuntimeDigest: digest([]byte("runtime")), Phase: "capture", Timeout: "10s", StdoutFile: "/work/out", Argv: []string{exe}}
		change(&s)
		if _, err := s.validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, s)
		}
	}
}

// A capture whose seal stops taking the artifact fails with the seal's reason, and its program ends at once instead of
// writing on.
func TestACaptureWhoseSealFailsEndsItsProgram(t *testing.T) {
	exe, _ := os.Executable()
	seal := serveStreams(t, func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
		_, _ = io.CopyN(io.Discard, pipe, 8<<20)
		return stream.Result{Error: "the repository is full: storage quota exceeded", Class: string(failure.StorageQuotaExceeded)}
	})
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "capture", Timeout: "60s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "flood"}, Stdout: "/point/dump"}
	attempt := t.TempDir()
	started := time.Now()
	err := runStep(t.Context(), s, digest([]byte("fixture")), seal, t.TempDir(), attempt)
	if failure.ClassOf(err) != failure.StorageQuotaExceeded || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
	if time.Since(started) > 20*time.Second {
		t.Fatal("the program wrote on after the seal failed")
	}
	if _, err := os.Stat(filepath.Join(attempt, "result.json")); !os.IsNotExist(err) {
		t.Fatal("the step reported a result")
	}
}

// A capture whose seal took other bytes than the program wrote fails as data that is not what its record says.
func TestACaptureTheSealTookOtherwiseFails(t *testing.T) {
	exe, _ := os.Executable()
	seal := serveStreams(t, func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
		_, _ = io.Copy(io.Discard, pipe)
		return stream.Result{Bytes: 1, Digest: digest([]byte("x"))}
	})
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "capture", Timeout: "10s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "output", "backup bytes"}, Stdout: "/point/dump"}
	if err := runStep(t.Context(), s, digest([]byte("fixture")), seal, t.TempDir(), t.TempDir()); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("%v (%q)", err, failure.ClassOf(err))
	}
}

// A restore step whose stream ends early, breaks or brings other bytes than the point's record fails as such, and its
// program is ended before it sees the end of its input and acts on it.
func TestARestoreStepsBrokenStreamEndsItsProgramFirst(t *testing.T) {
	exe, _ := os.Executable()
	artifact := bytes.Repeat([]byte("point bytes "), 1<<20)
	record := Input{Path: "/point/dump", Bytes: int64(len(artifact)), Digest: digest(artifact)}
	other := bytes.Clone(artifact)
	other[len(other)-1] = '!'
	for name, serve := range map[string]stream.Handler{
		"short": func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
			_, _ = pipe.Write(artifact[:len(artifact)/2])
			return stream.Result{Error: "a chunk does not match its SHA-256", Class: string(failure.VerifyMismatch)}
		},
		"other bytes": func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
			_, _ = pipe.Write(other)
			return stream.Result{Bytes: int64(len(other)), Digest: digest(other)}
		},
		"longer": func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
			_, _ = pipe.Write(append(bytes.Clone(artifact), "more"...))
			return stream.Result{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
				RuntimeDigest: digest([]byte("rt")), Phase: "restore", Timeout: "10s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
				Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "drain-act"}, Stdin: &record}
			err := runStep(t.Context(), s, digest([]byte("fixture")), serveStreams(t, serve), work, t.TempDir())
			if failure.ClassOf(err) != failure.VerifyMismatch {
				t.Fatalf("%v (%q)", err, failure.ClassOf(err))
			}
			if _, err := os.Stat(filepath.Join(work, "acted")); !os.IsNotExist(err) {
				t.Fatal("the program acted on a broken input")
			}
		})
	}
	// the whole artifact as recorded
	work := t.TempDir()
	whole := serveStreams(t, func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
		_, _ = pipe.Write(artifact)
		return stream.Result{Bytes: record.Bytes, Digest: record.Digest}
	})
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "restore", Timeout: "10s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "drain-act"}, Stdin: &record}
	if err := runStep(t.Context(), s, digest([]byte("fixture")), whole, work, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "acted")); err != nil {
		t.Fatal("the program did not act on its whole input")
	}
}

// A program that ended before a slow seal took its last bytes still hands them over whole: the step waits for the
// stream, not for a deadline of the program's own pipes.
func TestASlowSealTakesTheWholeOutputOfAProgramThatEnded(t *testing.T) {
	exe, _ := os.Executable()
	var got bytes.Buffer
	seal := serveStreams(t, func(_ context.Context, _ stream.Request, pipe io.ReadWriter) stream.Result {
		// all but the last bytes at once, then a pause longer than exec's WaitDelay: the program ended meanwhile
		c := stream.NewCounter()
		if _, err := io.CopyN(io.MultiWriter(&got, c), pipe, 2<<20-96<<10); err != nil {
			return stream.Result{Error: err.Error()}
		}
		time.Sleep(4 * time.Second)
		_, _ = io.Copy(io.MultiWriter(&got, c), pipe)
		return c.Result()
	})
	s := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Phase: "capture", Timeout: "60s", Env: map[string]string{"YOINK_FIXTURE": "yes"},
		Argv: []string{exe, "-test.run=^TestFixtureTool$", "--", "bulk"}, Stdout: "/point/dump"}
	attempt := t.TempDir()
	if err := runStep(t.Context(), s, digest([]byte("fixture")), seal, t.TempDir(), attempt); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(attempt, "result.json"))
	if err != nil || got.Len() != 2<<20 || !strings.Contains(string(raw), fmt.Sprintf(`"bytes":%d`, 2<<20)) {
		t.Fatalf("the seal took %d bytes: %s %v", got.Len(), raw, err)
	}
}

// fGetPipeSize is Linux's fcntl F_GETPIPE_SZ.
const fGetPipeSize = 1032

// The program's own pipes hold a repository chunk, as a stream's pipe does: with the kernel's 64 KiB the runner and the
// program took turns at every 64 KiB, a write and a wakeup each, within the step's CPU.
func TestAProgramsPipesHoldARepositoryChunk(t *testing.T) {
	exe, _ := os.Executable()
	artifact := bytes.Repeat([]byte("point bytes "), 1<<18)
	record := Input{Path: "/point/dump", Bytes: int64(len(artifact)), Digest: digest(artifact)}
	streams := serveStreams(t, func(_ context.Context, req stream.Request, pipe io.ReadWriter) stream.Result {
		c := stream.NewCounter()
		if req.Direction == stream.Restore {
			_, _ = pipe.Write(artifact)
			return stream.Result{Bytes: record.Bytes, Digest: record.Digest}
		}
		_, _ = io.Copy(c, pipe)
		return c.Result()
	})
	base := Step{RunID: "run", Index: 1, DataSetGeneration: 1, ProcedureGeneration: 1, Version: 1, DataSetUID: "data", ProcedureUID: "proc",
		RuntimeDigest: digest([]byte("rt")), Timeout: "10s", Env: map[string]string{"YOINK_FIXTURE": "yes"}}
	restore := base
	restore.Phase, restore.Stdin = "restore", &record
	restore.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "pipe-buffer", "stdin"}
	capture := base
	capture.Phase, capture.Stdout = "capture", "/point/dump"
	capture.Argv = []string{exe, "-test.run=^TestFixtureTool$", "--", "pipe-buffer", "stdout"}
	for name, s := range map[string]Step{"stdin": restore, "stdout": capture} {
		t.Run(name, func(t *testing.T) {
			if err := runStep(t.Context(), s, digest([]byte("fixture")), streams, t.TempDir(), t.TempDir()); err != nil {
				t.Fatal(err)
			}
		})
	}
}
