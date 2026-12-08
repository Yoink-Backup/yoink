// Package procedure runs one frozen action inside its preauthorized tool container.
package procedure

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/commandlog"
	"github.com/Yoink-Backup/yoink/internal/failure"

	"filippo.io/age"
)

// Input binds a materialized point file to its expected plaintext length and digest.
type Input struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	Digest string `json:"digest"`
}

// Grant identifies the credential contract of a frozen capture, prepare or into action: the binding source, its
// ClusterBackupGrant and its ClusterBindingFormat.
type Grant struct {
	From      string `json:"from"`
	GrantRef  string `json:"grantRef"`
	ConfigRef string `json:"configRef"`
}

// Step holds a compiled procedure action. The launcher supplies frozen CRs and resolved
// stepFileMode is the mode of the files a step's runner writes: the step group reads them, whichever user the step's
// runtime runs as (Step.User), as the platform's containers and the later steps do.
const stepFileMode = 0o640

// bindings. Only the procedure itself defines the executable and its arguments.
type Step struct {
	Grant Grant
	// Binding is the procedure binding the step's action names, empty for a step that binds nothing: only a step that
	// binds receives the binding's credentials.
	Binding             string
	RecoveryPointID     string
	RunID               string
	Index               int
	DataSetGeneration   int64
	ProcedureGeneration int64
	Version             int
	DataSetNamespace    string
	DataSetName         string
	DataSetUID          string
	ProcedureUID        string
	RuntimeDigest       string
	Phase               string
	Timeout             string
	Argv                []string
	Env                 map[string]string
	InheritEnv          []string
	Stdin               *Input
	// StdinPartial lets the program end before it has read all of Stdin, as a tool that reads an archive's table of
	// contents does.
	StdinPartial bool
	Stdout       string
	// StdoutFile is a file of /work the program's standard output becomes, for the steps after it in its run; it appears
	// whole only after the program succeeded.
	StdoutFile string
	AllowEmpty bool
	Outputs    map[string]string
	// SecretOutputs are a prepare step's: the files of /work it writes key material to, which the runner encrypts to
	// SecretRecipient, the run's age recipient, so that only the coordinator reads them.
	SecretOutputs map[string]string
	// StdoutSecret is the name of a prepare step's secret output that is its program's standard output, which the
	// runner keeps in memory and encrypts like a file output; empty when the step prints none.
	StdoutSecret    string
	SecretRecipient string
	// WritablePaths are the directories the tool writes besides /work and /tmp, each an empty directory of the run.
	WritablePaths []string
	// SeedFromImage are the writable directories that start as a copy of what the step's image holds there.
	SeedFromImage []string
	// Resources are the step's declared bounds from the frozen procedure, nil when it declares none.
	Resources *api.Resources
	// Failures are the lines of the tool's standard error that mean a class of the failure catalog.
	Failures []failure.Declared
	// Files are what the step's runtime adds to its image: files declared inline.
	Files *Files
	// User is the user the step's runtime runs its image as, 0 for the platform's step user: an upstream image whose
	// program only its own user may reach. The step stays in the step group, which owns the run volume.
	User int64
	// Capabilities are the capabilities the step's runtime adds to the restricted container (NET_BIND_SERVICE alone),
	// for an image whose program carries them as file capabilities.
	Capabilities []string
}

// toolStderr is where a step's native tool writes its standard error: the step container's own.
var toolStderr io.Writer = os.Stderr

var (
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	pointPath     = regexp.MustCompile(`^/point/([A-Za-z0-9_-][A-Za-z0-9._-]*/)*[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	workPath      = regexp.MustCompile(`^/work/([A-Za-z0-9_-][A-Za-z0-9._-]*/)*[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	envName       = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func (s Step) validate() (time.Duration, error) {
	if (s.Version != 1 && s.Version != 2) || s.RunID == "" || s.Index < 1 || s.DataSetGeneration < 1 || s.ProcedureGeneration < 1 || s.DataSetUID == "" || s.ProcedureUID == "" || !digestPattern.MatchString(s.RuntimeDigest) {
		return 0, errors.New("missing frozen DataSet, procedure or runtime identity")
	}
	if s.RecoveryPointID != "" && (s.Version != 2 || s.Phase == "capture" || !digestPattern.MatchString(s.RecoveryPointID)) {
		return 0, errors.New("a recovery point ID must pin a restore or verification launch")
	}
	// an into restores the final point its coordinator took, which it names
	if (s.Phase == "into" || s.Phase == "recover") && s.RecoveryPointID == "" {
		return 0, errors.New("an into or recover step pins the point it restores")
	}
	if _, extra := api.ExtraAction(s.Phase); !extra && !slices.Contains([]string{"prepare", "capture", "restore", "verify", "into", "recover"}, s.Phase) {
		return 0, errors.New("unknown procedure phase")
	}
	if s.Phase == "prepare" {
		// a prepare step never sees the point: it reads a live credential and hands its target key material
		if s.Stdin != nil || s.Stdout != "" || s.StdoutFile != "" || s.SecretRecipient == "" {
			return 0, errors.New("a prepare step has no streams of the point and encrypts to the run's recipient")
		}
		if _, err := age.ParseX25519Recipient(s.SecretRecipient); err != nil {
			return 0, errors.New("a prepare step's recipient is no age recipient")
		}
	}
	for name, path := range s.SecretOutputs {
		if s.Phase != "prepare" || name == "" || !workPath.MatchString(path) {
			return 0, errors.New("invalid secret output")
		}
	}
	if s.StdoutSecret != "" {
		if _, taken := s.SecretOutputs[s.StdoutSecret]; s.Phase != "prepare" || taken {
			return 0, errors.New("invalid secret output from standard output")
		}
	}
	timeout, err := time.ParseDuration(s.Timeout)
	if err != nil || timeout <= 0 || len(s.Argv) == 0 || len(s.Argv) > 256 || s.Argv[0] == "" {
		return 0, errors.New("expected a positive timeout and a command argument vector")
	}
	if strings.Contains(s.Argv[0], "/") && (!path.IsAbs(s.Argv[0]) || path.Clean(s.Argv[0]) != s.Argv[0]) {
		return 0, errors.New("a command path must be absolute and canonical")
	}
	for _, arg := range s.Argv {
		if strings.ContainsRune(arg, 0) {
			return 0, errors.New("invalid command argument")
		}
	}
	if s.StdinPartial && s.Stdin == nil {
		return 0, errors.New("only a step that reads stdin reads it partly")
	}
	if s.Stdin != nil && (!pointPath.MatchString(s.Stdin.Path) || s.Stdin.Bytes < 0 || !digestPattern.MatchString(s.Stdin.Digest)) {
		return 0, errors.New("stdin requires a point file, length and SHA-256")
	}
	if (s.Stdout != "" && (!pointPath.MatchString(s.Stdout) || s.Phase != "capture")) || (s.AllowEmpty && s.Stdout == "") {
		return 0, errors.New("only capture can publish stdout to a declared point file")
	}
	if s.StdoutFile != "" && (!workPath.MatchString(s.StdoutFile) || s.Stdout != "") {
		return 0, errors.New("stdout goes to one point file or one file of /work")
	}
	for name, path := range s.Outputs {
		if !slices.Contains([]string{"capture", "into", "recover", "restore", "verify"}, s.Phase) || name == "" || !workPath.MatchString(path) {
			return 0, errors.New("invalid step output")
		}
	}
	return timeout, nil
}

// arguments is the step's argument vector with each $(env.NAME) replaced by that variable of its environment; a name
// the environment lacks, or an unclosed or invalid reference, is an error.
func (s Step) arguments(env []string) ([]string, error) {
	values := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		values[k] = v
	}
	// the program's name is logged, so it names no variable
	if strings.Contains(s.Argv[0], "$(env.") {
		return nil, errors.New("the program's name names a variable of the step's environment")
	}
	out := make([]string, len(s.Argv))
	for i, arg := range s.Argv {
		var b strings.Builder
		for {
			prefix, tail, found := strings.Cut(arg, "$(env.")
			b.WriteString(prefix)
			if !found {
				break
			}
			name, rest, closed := strings.Cut(tail, ")")
			v, ok := values[name]
			if !closed || !envName.MatchString(name) || !ok {
				return nil, errors.New("an argument names no variable of the step's environment")
			}
			b.WriteString(v)
			arg = rest
		}
		out[i] = b.String()
	}
	return out, nil
}

func (s Step) environment() ([]string, error) {
	values := make(map[string]string, len(s.Env)+len(s.InheritEnv)+1)
	values["PATH"] = os.Getenv("PATH")
	for k, v := range s.Env {
		if !envName.MatchString(k) || k == "PATH" || strings.ContainsRune(v, 0) {
			return nil, errors.New("invalid procedure environment")
		}
		values[k] = v
	}
	for _, k := range s.InheritEnv {
		_, exists := values[k]
		v, found := os.LookupEnv(k)
		if !envName.MatchString(k) || exists || !found {
			return nil, errors.New("missing or duplicate bound environment variable")
		}
		values[k] = v
	}
	out := make([]string, 0, len(values))
	for k, v := range values {
		out = append(out, k+"="+v)
	}
	return out, nil
}

type result struct {
	StepDigest string            `json:"stepDigest"`
	Stdout     *Input            `json:"stdout,omitempty"`
	Outputs    map[string]string `json:"outputs,omitempty"`
	// Secrets are a prepare step's secret outputs, each encrypted to the run's recipient (SealSecret).
	Secrets map[string]string `json:"secrets,omitempty"`
}

// ExecuteFile reads a bounded regular file from the launcher's read-only mount.
func ExecuteFile(ctx context.Context, name, pin, point, work, attempt string) error {
	f, err := os.OpenFile(name, os.O_RDONLY|readNonblock, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxDocument {
		return errors.New("expected a regular frozen step file under the size limit")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxDocument+1))
	if err != nil {
		return err
	}
	return Execute(ctx, raw, pin, point, work, attempt)
}

// Execute checks the launcher's pin and executes the literal argv. point, work and attempt
// are mounts private to the run. A durable attempt directory prevents replay of uncertain work.
func Execute(ctx context.Context, raw []byte, pin, point, work, attempt string) error {
	if runtime.GOOS != "linux" {
		return errors.New("procedure steps require an isolated Linux tool runtime")
	}
	s, err := compileDocument(raw, pin)
	if err != nil {
		return err
	}
	return runStep(ctx, s, pin, point, work, attempt)
}

// runStep runs the step and classes its failure: the program's own failure, data that is not what its record says, its
// deadline, and everything else the platform's.
func runStep(ctx context.Context, s Step, pin, point, work, attempt string) error {
	err := execute(ctx, s, pin, point, work, attempt)
	switch {
	case err == nil || failure.ClassOf(err) != "":
		return err
	case errors.Is(err, context.DeadlineExceeded):
		return failure.Classed(failure.Timeout, err)
	}
	return failure.Classed(failure.PlatformError, err)
}

func execute(ctx context.Context, s Step, pin, point, work, attempt string) error {
	timeout, err := s.validate()
	if err != nil {
		return err
	}
	env, err := s.environment()
	if err != nil {
		return err
	}
	argv, err := s.arguments(env)
	if err != nil {
		return err
	}
	// the runtime's files as frozen, before the attempt starts
	if err := s.Files.check(); err != nil {
		return err
	}
	lease, err := os.OpenRoot(attempt)
	if err != nil {
		return err
	}
	defer lease.Close()
	files, err := os.OpenRoot(point)
	if err != nil {
		return err
	}
	defer files.Close()
	workFiles, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer workFiles.Close()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A replacement container must reconcile an interrupted command before starting a fresh attempt.
	claim, err := lease.OpenFile("started", os.O_CREATE|os.O_EXCL|os.O_WRONLY, stepFileMode)
	if err != nil {
		return fmt.Errorf("claim procedure attempt: %w", err)
	}
	_, writeErr := io.WriteString(claim, pin+"\n")
	if err := errors.Join(writeErr, claim.Sync(), claim.Close()); err != nil {
		return err
	}
	if err := syncDirectory(lease, "."); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env, cmd.Dir, cmd.WaitDelay = env, work, 3*time.Second
	inputHash := sha256.New()
	var input *os.File
	if s.Stdin != nil {
		in, err := files.OpenFile(strings.TrimPrefix(s.Stdin.Path, "/point/"), os.O_RDONLY|readNonblock, 0)
		if err != nil {
			return err
		}
		input = in
		defer in.Close()
		info, err := in.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != s.Stdin.Bytes {
			return failure.Classed(failure.VerifyMismatch, errors.New("input file type or size mismatch"))
		}
		// Verify BEFORE giving a native restore process access to its target.
		// Hash again while feeding stdin to catch an incomplete read or change.
		if _, err := io.Copy(inputHash, in); err != nil {
			return errors.New("could not read materialized input")
		}
		if fmt.Sprintf("sha256:%x", inputHash.Sum(nil)) != s.Stdin.Digest {
			return failure.Classed(failure.VerifyMismatch, errors.New("input file digest mismatch"))
		}
		if _, err := in.Seek(0, io.SeekStart); err != nil {
			return err
		}
		inputHash.Reset()
		cmd.Stdin = io.TeeReader(in, inputHash)
	}
	record := result{StepDigest: pin}
	tmp := ".yoink-" + rand.Text()
	outputHash := sha256.New()
	var output *os.File
	if s.Stdout != "" {
		if _, err := files.Lstat(strings.TrimPrefix(s.Stdout, "/point/")); !errors.Is(err, os.ErrNotExist) {
			return errors.New("capture destination exists or cannot be inspected")
		}
		output, err = files.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, stepFileMode)
		if err != nil {
			return err
		}
		defer files.Remove(tmp)
		defer output.Close()
		cmd.Stdout = io.MultiWriter(output, outputHash)
	}
	// a prepare step's standard output that is a secret output stays in memory, at most maxSecret bytes, and never
	// reaches /work or the step's evidence
	var printed *boundedBuffer
	if s.StdoutSecret != "" {
		printed = &boundedBuffer{limit: maxSecret}
		cmd.Stdout = printed
	}
	var workOutput *os.File
	if s.StdoutFile != "" {
		if _, err := workFiles.Lstat(strings.TrimPrefix(s.StdoutFile, "/work/")); !errors.Is(err, os.ErrNotExist) {
			return errors.New("stdout's work file exists or cannot be inspected")
		}
		workOutput, err = workFiles.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, stepFileMode)
		if err != nil {
			return err
		}
		defer workFiles.Remove(tmp)
		defer workOutput.Close()
		cmd.Stdout = workOutput
	}
	classes, err := failure.NewClassifier(s.Failures)
	if err != nil {
		return err
	}
	// the tool's standard error goes to the step container's, which only those who may read the namespace's Pod logs
	// read and the coordinator keeps a bounded copy of in the archive API; the cluster's log shipper must drop it.
	// Its standard output carries backup data and never goes there.
	cmd.Stderr = io.MultiWriter(classes, toolStderr)
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).With("stepDigest", pin, "phase", s.Phase, "step", s.Index)
	if err := commandlog.Run(cmd, logger); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return classes.Failed(fmt.Errorf("native command exited with code %d", exitErr.ExitCode()))
		}
		// the program did not start, or the platform's streams to it failed: not the program's failure
		return errors.New("native command or stream failed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if input != nil {
		count, err := input.Seek(0, io.SeekCurrent)
		switch {
		case err != nil:
			return err
		case count != s.Stdin.Bytes && s.StdinPartial:
			// a partial reader read what it needed of an input checked whole before it started
		case count != s.Stdin.Bytes:
			// the input matched its record before the program started: a program that exits without reading it all
			// failed itself
			return failure.Classed(failure.ToolFailed, fmt.Errorf("the native command read %d of its input's %d bytes", count, s.Stdin.Bytes))
		case fmt.Sprintf("sha256:%x", inputHash.Sum(nil)) != s.Stdin.Digest:
			return failure.Classed(failure.VerifyMismatch, errors.New("the native command's input changed while it read it"))
		}
	}
	if len(s.Outputs) > 0 {
		record.Outputs, err = scalarOutputs(workFiles, s.Outputs)
		if err != nil {
			return err
		}
	}
	if len(s.SecretOutputs) > 0 {
		record.Secrets, err = secretOutputs(workFiles, s.SecretOutputs, s.SecretRecipient)
		if err != nil {
			return err
		}
	}
	if printed != nil {
		if printed.over || printed.buf.Len() == 0 {
			return failure.Classed(failure.ToolFailed, fmt.Errorf("the secret output %s is no standard output of 1 to %d bytes", s.StdoutSecret, maxSecret))
		}
		sealed, err := SealSecret(printed.buf.Bytes(), s.SecretRecipient)
		if err != nil {
			return err
		}
		if record.Secrets == nil {
			record.Secrets = map[string]string{}
		}
		record.Secrets[s.StdoutSecret] = sealed
	}
	if output != nil {
		info, err := output.Stat()
		if err != nil {
			return err
		}
		if info.Size() == 0 && !s.AllowEmpty {
			return failure.Classed(failure.ToolFailed, errors.New("capture produced an empty artifact"))
		}
		if err := output.Sync(); err != nil {
			return err
		}
		if err := files.Link(tmp, strings.TrimPrefix(s.Stdout, "/point/")); err != nil {
			return fmt.Errorf("publish capture artifact: %w", err)
		}
		if err := syncDirectory(files, path.Dir(strings.TrimPrefix(s.Stdout, "/point/"))); err != nil {
			return err
		}
		record.Stdout = &Input{Path: s.Stdout, Bytes: info.Size(), Digest: fmt.Sprintf("sha256:%x", outputHash.Sum(nil))}
	}
	if workOutput != nil {
		name := strings.TrimPrefix(s.StdoutFile, "/work/")
		if err := errors.Join(workOutput.Sync(), workFiles.Link(tmp, name)); err != nil {
			return fmt.Errorf("publish stdout's work file: %w", err)
		}
		if err := syncDirectory(workFiles, path.Dir(name)); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return publishResult(lease, data)
}

func publishResult(root *os.Root, data []byte) error {
	tmp := ".result-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, stepFileMode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := root.Link(tmp, "result.json"); err != nil {
		return err
	}
	return syncDirectory(root, ".")
}

func syncDirectory(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// boundedBuffer keeps at most limit bytes of a program's output and notes whether it wrote more; it accepts every write,
// so a program that prints too much fails its step instead of seeing a broken pipe. It has no ReadFrom, so every byte
// passes Write.
type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); len(p) > room {
		b.over = true
		if room > 0 {
			b.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return b.buf.Write(p)
}

// maxSecret bounds a secret output: key material, which travels encrypted in the step's termination message.
const maxSecret = 1024

// secretOutputs reads each secret output file, a regular file of at most maxSecret bytes, and encrypts it to recipient.
func secretOutputs(root *os.Root, paths map[string]string, recipient string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	for name, path := range paths {
		f, err := root.OpenFile(strings.TrimPrefix(path, "/work/"), os.O_RDONLY|readNonblock, 0)
		if err != nil {
			return nil, failure.Classed(failure.ToolFailed, fmt.Errorf("the secret output %s: %w", name, err))
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxSecret {
			f.Close()
			return nil, failure.Classed(failure.ToolFailed, fmt.Errorf("the secret output %s is no regular file of 1 to %d bytes", name, maxSecret))
		}
		b, err := io.ReadAll(io.LimitReader(f, maxSecret+1))
		f.Close()
		if err != nil {
			return nil, err
		}
		sealed, err := SealSecret(b, recipient)
		if err != nil {
			return nil, err
		}
		out[name] = sealed
	}
	return out, nil
}

// SealSecret encrypts a prepare step's secret output to the run's age recipient, base64 for the step's report.
func SealSecret(plain []byte, recipient string) (string, error) {
	r, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		return "", err
	}
	var buf strings.Builder
	enc := base64.NewEncoder(base64.StdEncoding, &buf)
	w, err := age.Encrypt(enc, r)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(plain); err != nil {
		return "", err
	}
	if err := errors.Join(w.Close(), enc.Close()); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// OpenSecret decrypts a secret output that SealSecret encrypted, with the run's identity.
func OpenSecret(sealed string, identity *age.X25519Identity) ([]byte, error) {
	r, err := age.Decrypt(base64.NewDecoder(base64.StdEncoding, strings.NewReader(sealed)), identity)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(r, maxSecret+1))
}

func scalarOutputs(root *os.Root, paths map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(paths))
	for name, path := range paths {
		f, err := root.OpenFile(strings.TrimPrefix(path, "/work/"), os.O_RDONLY|readNonblock, 0)
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
			f.Close()
			return nil, errors.New("invalid capture scalar file")
		}
		b, err := io.ReadAll(io.LimitReader(f, 8193))
		f.Close()
		if err != nil || len(b) > 8192 {
			return nil, errors.New("could not read capture scalar")
		}
		v := strings.TrimSuffix(string(b), "\n")
		if v == "" || strings.ContainsAny(v, "\x00\r\n") || !utf8.ValidString(v) {
			return nil, errors.New("capture output must be one UTF-8 scalar")
		}
		out[name] = v
	}
	return out, nil
}
