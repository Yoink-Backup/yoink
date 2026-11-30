package procedure

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Files are files a runtime declares inline, each item's name and content: the step's container mounts them read-only
// in the directory MountPath, and the step runs only when they are mounted exactly as frozen.
type Files struct {
	MountPath string
	Items     map[string]string
}

// additions is what a runtime adds to its image, as its spec declares it.
type additions struct {
	Files *struct {
		MountPath string            `json:"mountPath"`
		Items     map[string]string `json:"items"`
	} `json:"files"`
	User         *int64   `json:"user"`
	Capabilities []string `json:"capabilities"`
}

// capabilities are the capabilities the runtime's image needs added (a program that carries them as file
// capabilities cannot execute in a container that drops all): NET_BIND_SERVICE alone, the one a restricted Pod may
// add, at most once.
func (a additions) capabilities() ([]string, error) {
	seen := map[string]bool{}
	for _, c := range a.Capabilities {
		if c != "NET_BIND_SERVICE" || seen[c] {
			return nil, fmt.Errorf("a runtime adds only the capability NET_BIND_SERVICE, once, not %q", c)
		}
		seen[c] = true
	}
	return a.Capabilities, nil
}

// maxUser is the largest user a runtime may name, Kubernetes' bound.
const maxUser = 1<<31 - 1

// user is the user the runtime's image runs its program as, 0 for the platform's step user.
func (a additions) user() (int64, error) {
	if a.User == nil {
		return 0, nil
	}
	if *a.User < 1 || *a.User > maxUser {
		return 0, fmt.Errorf("a runtime's user is a non-root user ID up to %d", maxUser)
	}
	return *a.User, nil
}

// maxFiles bounds the bytes of a runtime's files.
const maxFiles = 256 << 10

// fileName is a plain file name that is also a ConfigMap key: the step's plan carries the files
var fileName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,252}$`)

// compile checks the files against the step's writable paths and returns them.
func (a additions) compile(writable []string) (*Files, error) {
	f := a.Files
	if f == nil {
		return nil, nil
	}
	if len(f.Items) == 0 || len(f.Items) > 64 {
		return nil, errors.New("a runtime's files hold 1 to 64 items")
	}
	size := 0
	for name, content := range f.Items {
		if !fileName.MatchString(name) || name == "." || name == ".." {
			return nil, fmt.Errorf("file name %q is no plain name", name)
		}
		size += len(content)
	}
	// the step's plan ConfigMap holds them twice, in the step document and as its own keys, within its 1 MiB
	if size > maxFiles {
		return nil, fmt.Errorf("a runtime's files hold at most %d bytes", maxFiles)
	}
	if !absoluteDirectory(f.MountPath) {
		return nil, fmt.Errorf("mount path %q is no absolute directory", f.MountPath)
	}
	for _, r := range slices.Concat(reservedPaths, writable) {
		if overlaps(f.MountPath, r) {
			return nil, fmt.Errorf("mount path %q overlaps %q", f.MountPath, r)
		}
	}
	return &Files{MountPath: f.MountPath, Items: f.Items}, nil
}

func absoluteDirectory(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && p != "/" && !strings.ContainsRune(p, 0)
}

// overlaps reports whether one of the directories a and b is the other or lies beneath it.
func overlaps(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// check reports whether the runtime's files are mounted exactly as the frozen step declares them.
func (f *Files) check() error {
	if f == nil {
		return nil
	}
	dir, err := os.OpenRoot(f.MountPath)
	if err != nil {
		return fmt.Errorf("the runtime's files: %w", err)
	}
	defer dir.Close()
	for name, want := range f.Items {
		b, err := dir.ReadFile(name)
		if err != nil {
			return fmt.Errorf("the runtime's file %s: %w", name, err)
		}
		if string(b) != want {
			return fmt.Errorf("the runtime's file %s differs from the frozen runtime's", name)
		}
	}
	return nil
}
