// Package archivebucket reads the backups that the copier of earlier versions made of archive buckets (locked buckets of
// another writer that only ever add objects, such as a log archive): each a tar of the versions that arrived in one
// window, every entry with its source version in a PAX record. The copier makes no such backup any more, since such a
// bucket is backed up as a DataSet with a procedure; `--offline restore` keeps restoring the existing ones.
package archivebucket

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	// Kind is the data set kind of an archive bucket's backups.
	Kind = "archive-bucket"
	// Format is a backup's payload: a tar of the versions.
	Format = "archive-bucket-tar"
	// VersionRecord is the PAX record that carries an entry's source version.
	VersionRecord = "YOINK.source-version"
)

// Entry is one version in a backup's tar.
type Entry struct {
	Key      string
	Version  string
	Size     int64
	Modified time.Time // when it arrived
}

// Read reads a backup's tar, calling visit with each version and its body, and counts the versions and their bytes.
func Read(r io.Reader, visit func(Entry, io.Reader) error) (int, int64, error) {
	tr := tar.NewReader(r)
	var n int
	var size int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return n, size, nil
		}
		if err != nil {
			return n, size, err
		}
		version := h.PAXRecords[VersionRecord]
		if h.Typeflag != tar.TypeReg || version == "" {
			return n, size, fmt.Errorf("entry %d is no version of the archive", n)
		}
		if err := visit(Entry{Key: h.Name, Version: version, Size: h.Size, Modified: h.ModTime.UTC()}, tr); err != nil {
			return n, size, err
		}
		n++
		size += h.Size
	}
}
