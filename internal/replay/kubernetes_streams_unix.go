//go:build unix

package replay

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// streams are this program's ends of a run's named pipes in the claim. Each pipe also has a holder: an end this program
// opens for the other direction, so that opening never waits for the container and a reader sees no end of its
// output before the container ended (end closes the holders).
type streams struct {
	stdin, stdout, stderr *os.File
	holders               []*os.File
	once                  sync.Once
}

// openStreams makes the named pipes stdout, stderr and, with input, stdin in dir and opens this program's ends.
func openStreams(dir string, input bool) (*streams, error) {
	s := &streams{}
	names := []string{"stdout", "stderr"}
	if input {
		names = append(names, "stdin")
	}
	for _, n := range names {
		if err := unix.Mkfifo(filepath.Join(dir, n), 0o600); err != nil {
			return nil, fmt.Errorf("the named pipe %s: %w", n, err)
		}
	}
	open := func(n string, flag int) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, n), flag|syscall.O_NONBLOCK, 0)
	}
	var err error
	for _, out := range []struct {
		name string
		f    **os.File
	}{{"stdout", &s.stdout}, {"stderr", &s.stderr}} {
		if *out.f, err = open(out.name, os.O_RDONLY); err != nil {
			s.close()
			return nil, err
		}
		holder, err := open(out.name, os.O_WRONLY)
		if err != nil {
			s.close()
			return nil, err
		}
		s.holders = append(s.holders, holder)
	}
	if input {
		holder, err := open("stdin", os.O_RDONLY)
		if err != nil {
			s.close()
			return nil, err
		}
		s.holders = append(s.holders, holder)
		if s.stdin, err = open("stdin", os.O_WRONLY); err != nil {
			s.close()
			return nil, err
		}
	}
	return s, nil
}

// copy streams stdin into the container and its output into stdout and stderr until end; the channel gets the first
// error of the output's copies once both are done. One copy writes at a time, so standard output and error given as one
// writer, or as writers into one (an io.MultiWriter), reach it whole even when it is not safe for concurrent use, such
// as a bytes.Buffer, whose ReadFrom an io.Copy would otherwise call from both copies at once.
func (s *streams) copy(stdin io.Reader, stdout, stderr io.Writer) <-chan error {
	var mu sync.Mutex
	stdout, stderr = &serialWriter{mu: &mu, w: stdout}, &serialWriter{mu: &mu, w: stderr}
	if s.stdin != nil {
		go func() {
			_, _ = io.Copy(s.stdin, stdin)
			_ = s.stdin.Close()
		}()
	}
	done := make(chan error, 2)
	for _, c := range []struct {
		from *os.File
		to   io.Writer
	}{{s.stdout, stdout}, {s.stderr, stderr}} {
		go func() {
			_, err := io.Copy(c.to, c.from)
			done <- err
		}()
	}
	result := make(chan error, 1)
	go func() { result <- errors.Join(<-done, <-done) }()
	return result
}

// serialWriter writes into w while it holds mu, which the writers of one run share. It has no ReadFrom, so io.Copy
// writes into it only through Write.
type serialWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *serialWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// end closes the holders once the container ended: the output's readers then read what is left and stop, and a write
// of input that the container no longer reads stops.
func (s *streams) end() {
	s.once.Do(func() {
		for _, h := range s.holders {
			_ = h.Close()
		}
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
	})
}

func (s *streams) close() {
	s.end()
	for _, f := range []*os.File{s.stdout, s.stderr} {
		if f != nil {
			_ = f.Close()
		}
	}
}

// EngineExec is the command `engine-exec` that the Kubernetes engine runs in a container in front of its entrypoint:
// it connects the standard streams to the named pipes its flags name (--stdin, --stdout, --stderr; standard input
// stays as it is without --stdin) and replaces itself with the program after "--", with its arguments and environment.
// It returns only when it could not: 127 when the program does not exist, else 126.
func EngineExec(args []string) int {
	paths := map[string]string{}
	i := 0
	for ; i+1 < len(args) && args[i] != "--"; i += 2 {
		paths[args[i]] = args[i+1]
	}
	if i >= len(args) || args[i] != "--" || i+1 >= len(args) {
		fmt.Fprintln(os.Stderr, "usage: yoink engine-exec [--stdin <pipe>] --stdout <pipe> --stderr <pipe> -- <program> [<argument>...]")
		return 2
	}
	argv := args[i+1:]
	for _, s := range []struct {
		flag string
		fd   int
		mode int
	}{{"--stdout", 1, os.O_WRONLY}, {"--stderr", 2, os.O_WRONLY}, {"--stdin", 0, os.O_RDONLY}} {
		path, ok := paths[s.flag]
		if !ok {
			continue
		}
		// the input's pipe opens without waiting: the engine holds its writer open from before the container started
		// until it wrote the whole input, and a reader of its own besides, so a pipe without a writer holds only the end
		// of an input that is already there; a blocking open would wait for a writer that never comes
		mode := s.mode
		if mode == os.O_RDONLY {
			mode |= unix.O_NONBLOCK
		}
		f, err := os.OpenFile(path, mode, 0)
		if err == nil && mode != s.mode {
			err = unix.SetNonblock(int(f.Fd()), false)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "engine-exec: %v\n", err)
			return 126
		}
		if err := unix.Dup2(int(f.Fd()), s.fd); err != nil {
			fmt.Fprintf(os.Stderr, "engine-exec: %v\n", err)
			return 126
		}
		_ = f.Close()
	}
	program, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "engine-exec: %v\n", err)
		return 127
	}
	err = syscall.Exec(program, argv, os.Environ())
	fmt.Fprintf(os.Stderr, "engine-exec: %s: %v\n", program, err)
	return 126
}
