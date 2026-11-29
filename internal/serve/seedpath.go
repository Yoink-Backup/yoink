package serve

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// seedPath copies a directory of a step's own image into the empty writable directory the step then mounts in its
// place (a procedure step's seedFromImage): regular files with their permission bits, directories and symbolic links as
// they are. Anything else the directory holds, such as a device or a socket, fails the copy.
func seedPath(args []string) error {
	if len(args) != 2 {
		return errors.New("seed-path <from> <to>")
	}
	from, to := args[0], args[1]
	if info, err := os.Stat(from); err != nil || !info.IsDir() {
		return fmt.Errorf("the seeded directory %s: %w", from, errors.Join(err, errors.New("no directory")))
	}
	count := 0
	err := filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		dest := filepath.Join(to, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			if rel == "." {
				return nil
			}
			return os.Mkdir(dest, info.Mode().Perm()|0o700)
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, dest)
		case d.Type().IsRegular():
			count++
			return copyFile(p, dest, info.Mode().Perm())
		}
		return fmt.Errorf("%s is no file, directory or link", p)
	})
	if err != nil {
		return fmt.Errorf("seed from the image's directory %s: %w", from, err)
	}
	fmt.Fprintf(os.Stderr, "seeded %d files of %s\n", count, from)
	return nil
}

func copyFile(from, to string, mode fs.FileMode) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return errors.Join(err, out.Close())
	}
	return out.Close()
}
