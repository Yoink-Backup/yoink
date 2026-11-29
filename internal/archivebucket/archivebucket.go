// Package archivebucket is how an archive bucket is copied into its remote repository: a locked bucket that only ever
// adds objects, below a prefix, one directory per source and below it one per event date (<prefix><source>/<yyyy>/<mm>/<dd>/),
// as a log shipper writes them. Its own bucket is its in-region copy; the copier copies every version into the second
// region, which versions one backup holds and the tar that carries them are defined here.
//
// The copier copies every version once, by when it arrived (its LastModified), in one backup per arrival window of
// Interval: a window's backup holds the versions that arrived in it under the event dates of the window's day, the day
// before and the day after, which is where nearly every event lands. What arrives under another date is late: once a
// day ended, one late backup holds every version that arrived that day under the dates of the scan before it (ScanDays),
// and any after the day after. A version dated earlier than the scan is not copied.
//
// A backup's run says which window or day it is, so the copier finds what it copied from a listing alone: a window's
// runs start at the window's start and lie in its first half, a day's late runs in the second half of the next day's
// first window. Each attempt takes the next unused run, since a failed attempt's parts cannot be replaced.
package archivebucket

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	// Kind is the data set kind of an archive bucket's backups.
	Kind = "archive-bucket"
	// Format is a backup's payload: a tar of the versions (NewWriter).
	Format = "archive-bucket-tar"
	// Interval is the length of an arrival window.
	Interval = 15 * time.Minute
	// ScanDays is how far before the day of its arrival a late version's date may lie, by default.
	ScanDays = 35
	// VersionRecord is the PAX record that carries an entry's source version.
	VersionRecord = "YOINK.source-version"
	day           = 24 * time.Hour
	runLayout     = "20060102t150405z"
)

// Scope is what a backup holds: the versions of one window or a day's late versions.
type Scope string

// The scopes of a backup.
const (
	ScopeWindow Scope = "window"
	ScopeLate   Scope = "late"
)

// Runs are the runs a scope's backup may have, in the order the copier tries them: a window's (start: the window's
// start) or a day's late ones (start: the day's midnight).
func Runs(scope Scope, start time.Time) []string {
	first := start.UTC()
	if scope == ScopeLate {
		first = first.Add(day + Interval/2)
	}
	out := make([]string, 0, int(Interval/2/time.Second))
	for s := time.Duration(0); s < Interval/2; s += time.Second {
		out = append(out, strings.ToLower(first.Add(s).Format(runLayout)))
	}
	return out
}

// RunOf reads which scope and start a run belongs to; the scope is "" for a run of neither.
func RunOf(run string) (Scope, time.Time) {
	t, err := time.Parse(runLayout, run)
	if err != nil {
		return "", time.Time{}
	}
	window := t.Truncate(Interval)
	switch offset := t.Sub(window); {
	case offset < Interval/2:
		return ScopeWindow, window
	case window.Equal(window.Truncate(day)):
		return ScopeLate, window.Add(-day)
	}
	return "", time.Time{}
}

// InWindowScope says whether a version dated date belongs to the backup of a window of the day windowDay, rather than
// to that day's late one.
func InWindowScope(windowDay, date time.Time) bool {
	d := date.Sub(windowDay.UTC().Truncate(day))
	return d >= -day && d <= day
}

// DateOf reads the event date of a key below a source's directory dir (<prefix><source>/); false for any other key.
func DateOf(key, dir string) (time.Time, bool) {
	rest, ok := strings.CutPrefix(key, dir)
	if !ok || len(rest) < len("2006/01/02/") {
		return time.Time{}, false
	}
	t, err := time.Parse("2006/01/02/", rest[:len("2006/01/02/")])
	return t, err == nil
}

// DatePrefix is the directory of one event date below a source's directory.
func DatePrefix(dir string, date time.Time) string { return dir + date.UTC().Format("2006/01/02/") }

// Entry is one version in a backup's tar.
type Entry struct {
	Key      string
	Version  string
	Size     int64
	Modified time.Time // when it arrived
}

// Writer writes a backup's tar.
type Writer struct{ tw *tar.Writer }

// NewWriter writes the tar to w.
func NewWriter(w io.Writer) *Writer { return &Writer{tw: tar.NewWriter(w)} }

// Add writes one version, whose body must hold exactly its size.
func (w *Writer) Add(e Entry, body io.Reader) error {
	if e.Key == "" || e.Version == "" || e.Size < 0 {
		return errors.New("an entry needs its key, version and size")
	}
	h := &tar.Header{
		Typeflag: tar.TypeReg, Name: e.Key, Size: e.Size, Mode: 0o600, ModTime: e.Modified.UTC(), Format: tar.FormatPAX,
		PAXRecords: map[string]string{VersionRecord: e.Version},
	}
	if err := w.tw.WriteHeader(h); err != nil {
		return err
	}
	n, err := io.Copy(w.tw, io.LimitReader(body, e.Size))
	if err != nil {
		return err
	}
	if n != e.Size {
		return fmt.Errorf("%s version %s: %d of %d bytes", e.Key, e.Version, n, e.Size)
	}
	return nil
}

// Close ends the tar.
func (w *Writer) Close() error { return w.tw.Close() }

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
