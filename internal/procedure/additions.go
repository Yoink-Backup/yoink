package procedure

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Tool is a directory of another image that a runtime adds to its steps: before the step runs, its runner copies From
// out of the tool's image, pinned by Digest and pulled as Image, and the step's container mounts the copy read-only at
// MountPath. A procedure takes an interpreter or a library this way from its own project's image, beside the target's
// upstream image, instead of an image built for it.
type Tool struct {
	Name, Digest, Image, From, MountPath string
}

// Files are files a runtime declares inline, each item's name and content: the step's container mounts them read-only
// in the directory MountPath, and the step runs only when they are mounted exactly as frozen.
type Files struct {
	MountPath string
	Items     map[string]string
}

// additions is what a runtime adds to its image, as its spec declares it.
type additions struct {
	Tools []struct {
		Name  string `json:"name"`
		Image struct {
			Digest   string `json:"digest"`
			Platform string `json:"platform"`
			Sources  []struct {
				Registry string `json:"registry"`
			} `json:"sources"`
		} `json:"image"`
		From      string `json:"from"`
		MountPath string `json:"mountPath"`
	} `json:"tools"`
	Files *struct {
		MountPath string            `json:"mountPath"`
		Items     map[string]string `json:"items"`
	} `json:"files"`
	Path []string `json:"path"`
}

// maxFiles bounds the bytes of a runtime's files.
const maxFiles = 256 << 10

var (
	toolName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)
	// fileName is a plain file name that is also a ConfigMap key: the step's plan carries the files
	fileName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,252}$`)
)

// compile checks the additions against the step's writable paths and returns the step's tools, files and PATH.
func (a additions) compile(writable []string) ([]Tool, *Files, []string, error) {
	if len(a.Tools) > 8 || len(a.Path) > 32 {
		return nil, nil, nil, errors.New("a runtime adds at most 8 tools and 32 PATH entries")
	}
	mounts := slices.Clone(writable)
	mount := func(p string) error {
		if !absoluteDirectory(p) {
			return fmt.Errorf("mount path %q is no absolute directory", p)
		}
		for _, r := range reservedPaths {
			if overlaps(p, r) {
				return fmt.Errorf("mount path %q is the step runner's", p)
			}
		}
		for _, m := range mounts {
			if overlaps(p, m) {
				return fmt.Errorf("mount path %q overlaps %q", p, m)
			}
		}
		mounts = append(mounts, p)
		return nil
	}
	var tools []Tool
	for _, t := range a.Tools {
		if !toolName.MatchString(t.Name) || slices.ContainsFunc(tools, func(o Tool) bool { return o.Name == t.Name }) {
			return nil, nil, nil, fmt.Errorf("tool name %q is no distinct DNS label", t.Name)
		}
		if !digestPattern.MatchString(t.Image.Digest) || !matchesPlatform(t.Image.Platform) {
			return nil, nil, nil, fmt.Errorf("tool %s needs an image pinned by digest for this platform", t.Name)
		}
		i := slices.IndexFunc(t.Image.Sources, func(s struct {
			Registry string `json:"registry"`
		}) bool {
			return s.Registry != ""
		})
		if i < 0 {
			return nil, nil, nil, fmt.Errorf("tool %s names no registry source", t.Name)
		}
		if !absoluteDirectory(t.From) {
			return nil, nil, nil, fmt.Errorf("tool %s copies no absolute directory", t.Name)
		}
		if err := mount(t.MountPath); err != nil {
			return nil, nil, nil, err
		}
		tools = append(tools, Tool{Name: t.Name, Digest: t.Image.Digest, Image: t.Image.Sources[i].Registry + "@" + t.Image.Digest, From: t.From, MountPath: t.MountPath})
	}
	var files *Files
	if f := a.Files; f != nil {
		if len(f.Items) == 0 || len(f.Items) > 64 {
			return nil, nil, nil, errors.New("a runtime's files hold 1 to 64 items")
		}
		size := 0
		for name, content := range f.Items {
			if !fileName.MatchString(name) || name == "." || name == ".." {
				return nil, nil, nil, fmt.Errorf("file name %q is no plain name", name)
			}
			size += len(content)
		}
		// the step's plan ConfigMap holds them twice, in the step document and as its own keys, within its 1 MiB
		if size > maxFiles {
			return nil, nil, nil, fmt.Errorf("a runtime's files hold at most %d bytes", maxFiles)
		}
		if err := mount(f.MountPath); err != nil {
			return nil, nil, nil, err
		}
		files = &Files{MountPath: f.MountPath, Items: f.Items}
	}
	for _, p := range a.Path {
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || strings.ContainsAny(p, ":\x00") {
			return nil, nil, nil, fmt.Errorf("PATH entry %q is no absolute directory", p)
		}
	}
	return tools, files, a.Path, nil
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

// lookPath finds a command's executable on the runtime's PATH, as a shell would; a name with a slash is its own path.
func lookPath(name string, dirs []string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s is on none of the runtime's PATH entries", name)
}
