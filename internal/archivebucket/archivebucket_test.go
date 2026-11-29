package archivebucket_test

import (
	"archive/tar"
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
)

func at(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// writeTar writes a backup's tar as the copier of earlier versions did: each version with its source version in a PAX
// record.
func writeTar(t *testing.T, entries []archivebucket.Entry, bodies []string) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for i, e := range entries {
		h := &tar.Header{Typeflag: tar.TypeReg, Name: e.Key, Size: e.Size, Mode: 0o600, ModTime: e.Modified, Format: tar.FormatPAX,
			PAXRecords: map[string]string{archivebucket.VersionRecord: e.Version}}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, bodies[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestATarIsReadWithEveryVersionAndItsID(t *testing.T) {
	entries := []archivebucket.Entry{
		{Key: "events/source_cluster=inner/2026/11/28/1-a.log.gz", Version: "v1", Size: 3, Modified: at("2026-11-28T10:15:01Z")},
		{Key: "events/source_cluster=inner/2026/11/28/1-a.log.gz", Version: "v2", Size: 0, Modified: at("2026-11-28T10:16:00Z")},
	}
	var got []archivebucket.Entry
	n, size, err := archivebucket.Read(writeTar(t, entries, []string{"abc", ""}), func(e archivebucket.Entry, body io.Reader) error {
		b, _ := io.ReadAll(body)
		if int64(len(b)) != e.Size {
			t.Errorf("%s: %d bytes", e.Key, len(b))
		}
		got = append(got, e)
		return nil
	})
	if err != nil || n != 2 || size != 3 {
		t.Fatalf("read %d %d %v", n, size, err)
	}
	for i, e := range got {
		if e.Key != entries[i].Key || e.Version != entries[i].Version || !e.Modified.Equal(entries[i].Modified) {
			t.Errorf("entry %d: %+v", i, e)
		}
	}
}

// An entry without its source version is no version of the archive.
func TestAnEntryWithoutItsVersionIsRefused(t *testing.T) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	_ = w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "k", Size: 1, Mode: 0o600})
	_, _ = io.WriteString(w, "x")
	_ = w.Close()
	if _, _, err := archivebucket.Read(&buf, func(archivebucket.Entry, io.Reader) error { return nil }); err == nil {
		t.Fatal("read an entry without its version")
	}
}
