//go:build unix

package replay_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Yoink-Backup/yoink/internal/replay"
)

// the test binary is the wrapper when the test starts it so (TestEngineExecConnectsThePipesAndBecomesTheProgram)
func init() {
	if os.Getenv("YOINK_TEST_ENGINE_EXEC") == "1" {
		os.Exit(replay.EngineExec(os.Args[1:]))
	}
}

func wrapper(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "YOINK_TEST_ENGINE_EXEC=1")
	return cmd
}

func TestEngineExecConnectsThePipesAndBecomesTheProgram(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"stdin", "stdout", "stderr"} {
		if err := unix.Mkfifo(filepath.Join(dir, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := wrapper(t, "--stdout", filepath.Join(dir, "stdout"), "--stderr", filepath.Join(dir, "stderr"), "--stdin", filepath.Join(dir, "stdin"),
		"--", "sh", "-c", "cat; echo a message >&2; exit 5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	outs := make(chan []byte, 2)
	for _, n := range []string{"stdout", "stderr"} {
		go func() {
			f, err := os.Open(filepath.Join(dir, n))
			if err != nil {
				outs <- []byte(err.Error())
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			outs <- append([]byte(n+":"), b...)
		}()
	}
	in, err := os.OpenFile(filepath.Join(dir, "stdin"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = in.WriteString("the input")
	_ = in.Close()
	err = cmd.Wait()
	got := map[string]bool{string(<-outs): true, string(<-outs): true}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 5 {
		t.Fatalf("exit %v", err)
	}
	if !got["stdout:the input"] || !got["stderr:a message\n"] {
		t.Fatalf("streams %v", got)
	}
}

func TestEngineExecFailsWithoutTheProgram(t *testing.T) {
	var errOut bytes.Buffer
	cmd := wrapper(t, "--", "/no/such/program")
	cmd.Stderr = &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 127 {
		t.Fatalf("exit %v: %s", err, errOut.String())
	}
}

// The engine writes a short input and closes its end before the container's wrapper opens the pipe; it keeps a reader
// of its own open, so the input waits in the pipe, and the wrapper must read it instead of waiting for a writer.
func TestEngineExecReadsAnInputWhoseWriterClosedBeforeItStarted(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"stdin", "stdout", "stderr"} {
		if err := unix.Mkfifo(filepath.Join(dir, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	holder, err := os.OpenFile(filepath.Join(dir, "stdin"), os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	in, err := os.OpenFile(filepath.Join(dir, "stdin"), os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = in.WriteString("short input")
	_ = in.Close()
	outs := make(chan string, 2)
	for _, n := range []string{"stdout", "stderr"} {
		go func() {
			f, err := os.Open(filepath.Join(dir, n))
			if err != nil {
				outs <- err.Error()
				return
			}
			defer f.Close()
			b, _ := io.ReadAll(f)
			outs <- n + ":" + string(b)
		}()
	}
	cmd := wrapper(t, "--stdout", filepath.Join(dir, "stdout"), "--stderr", filepath.Join(dir, "stderr"), "--stdin", filepath.Join(dir, "stdin"), "--", "cat")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the wrapper waited for a writer of its input")
	}
	got := map[string]bool{<-outs: true, <-outs: true}
	if !got["stdout:short input"] {
		t.Fatalf("streams %v", got)
	}
}
