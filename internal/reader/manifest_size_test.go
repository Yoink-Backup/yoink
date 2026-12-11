package reader_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// padded is the manifest with whitespace after it up to size bytes: a manifest of a point with many references, which
// the repository accepts up to repository.MaxManifest.
func padded(t *testing.T, size int) []byte {
	t.Helper()
	m := manifest(t)
	return append(m, bytes.Repeat([]byte(" "), size-len(m))...)
}

// A large data set's manifest outgrows a few MiB long before the repository's bound: the reader reads every manifest the
// repository accepts, and its location stays up.
func TestAManifestUpToTheRepositorysBoundIsRead(t *testing.T) {
	srv, r, reg := setup(t)
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", padded(t, 5<<20), written.Add(time.Minute), nil)
	}
	r.Poll(context.Background())
	out := series(reg)
	for _, loc := range []string{"region-a", "region-b"} {
		for _, want := range []string{
			`yoink_newest_timestamp_seconds{dataset="web-app/web-app-postgresql",location="` + loc + `"} ` + itoa(written.Add(time.Minute).Unix()),
			`yoink_reader_up{location="` + loc + `"} 1`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("no %s in\n%s", want, out)
			}
		}
	}
}

// A point whose manifest cannot be read turns its location's reader_up to 0: the reader says which point it could not
// read and why, so that a location that is down names its cause.
func TestAPointThatCannotBeReadNamesItsCause(t *testing.T) {
	srv, r, reg := setup(t)
	var log bytes.Buffer
	r.Log = slog.New(slog.NewTextHandler(&log, nil))
	written := time.Date(2026, 11, 24, 4, 10, 0, 0, time.UTC)
	for _, b := range []string{"a-r30", "b-r30"} {
		srv.Store(b, dir+"data/00000.age", []byte("age"), written, nil)
		srv.Store(b, dir+"manifest.json", padded(t, repository.MaxManifest+1), written.Add(time.Minute), nil)
	}
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, `yoink_reader_up{location="region-a"} 0`) {
		t.Fatalf("region-a is up:\n%s", out)
	}
	for _, want := range []string{"point not read", "location=region-a", "bucket=a-r30", "dataSet=web-app/web-app-postgresql", "run=20261124t040000z", "manifest exceeds the supported size"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("no %q in the log:\n%s", want, log.String())
		}
	}
}
