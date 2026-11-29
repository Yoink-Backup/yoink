package copier_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// earlierWrite stores body under key right before the copier's first write of it, after its listing: the write of an
// earlier pass that the listing did not show yet.
type earlierWrite struct {
	next     http.RoundTripper
	srv      *s3test.Server
	bucket   string
	key      string
	body     []byte
	happened bool
}

func (e *earlierWrite) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+e.key) && !e.happened {
		e.happened = true
		e.srv.Store(e.bucket, e.key, e.body, e.srv.Now(), nil)
	}
	return e.next.RoundTrip(r)
}

// withEarlierWrite makes the copier meet an earlier write of body under the remote copy's key.
func withEarlierWrite(t *testing.T, srv *s3test.Server, bucket, key string, body []byte) (*earlierWrite, func(string, placement.Store) (store.Store, error)) {
	t.Helper()
	w := &earlierWrite{srv: srv, bucket: bucket, key: key, body: body}
	return w, func(_ string, st placement.Store) (store.Store, error) {
		c := srv.Client(st.Region, "copier")
		next := c.HTTP.Transport
		if next == nil {
			next = http.DefaultTransport
		}
		w.next = next
		c.HTTP = &http.Client{Transport: w}
		return c.Bucket(st.Bucket), nil
	}
}

// A pass killed after some writes, at its deadline for example, leaves objects the next pass finds written already
// (412 to If-None-Match: *). The same bytes count as written and the copy moves on; other bytes fail it loudly.
func TestACopyFindingItsObjectWrittenAlreadyMovesOnWhenItHoldsTheSameBytes(t *testing.T) {
	srv := stand(t)
	now := time.Now().UTC().Truncate(time.Second)
	srv.Now = func() time.Time { return now }
	backup(t, srv, "20261124t040000z", true)
	part := "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00000.age"
	c := newCopier(t, srv)
	w, client := withEarlierWrite(t, srv, "b-r30", part, srv.Object("a-r30", part).Body)
	c.Store = client
	res, err := c.Once(context.Background())
	if !w.happened {
		t.Fatal("the copier never wrote the part")
	}
	if err != nil || res.Failed != 0 {
		t.Fatalf("an earlier write of the same bytes fails nothing: %+v %v", res, err)
	}
	// its lock's start shows in the next listing, which lets the manifest follow its parts
	res, err = newCopier(t, srv).Once(context.Background())
	if err != nil || res.Failed != 0 || res.Copied != 1 {
		t.Fatalf("the next pass completes the copy: %+v %v", res, err)
	}
	for _, k := range srv.Keys("a-r30") {
		if !bytes.Equal(srv.Object("b-r30", k).Body, srv.Object("a-r30", k).Body) {
			t.Fatalf("%s was not copied", k)
		}
	}
}

func TestACopyFindingOtherBytesUnderItsKeyFailsNamingBothChecksums(t *testing.T) {
	srv := stand(t)
	now := time.Now().UTC().Truncate(time.Second)
	srv.Now = func() time.Time { return now }
	backup(t, srv, "20261124t040000z", true)
	part := "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00000.age"
	var logs bytes.Buffer
	c := newCopier(t, srv)
	w, client := withEarlierWrite(t, srv, "b-r30", part, []byte("other bytes"))
	c.Store = client
	c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	res, _ := c.Once(context.Background())
	if !w.happened {
		t.Fatal("the copier never wrote the part")
	}
	if res.Failed == 0 || !strings.Contains(logs.String(), "other bytes") || !strings.Contains(logs.String(), "md5") {
		t.Fatalf("other bytes under the key must fail the copy loudly: %+v\n%s", res, logs.String())
	}
}

// An archive batch's parts are encrypted afresh for every attempt, so an earlier attempt's part that the run listing
// did not show never holds the same bytes: the batch leaves that run to its leftover and takes the next.
func TestAnArchiveBatchMeetingAnUnlistedEarlierAttemptTakesTheNextRun(t *testing.T) {
	now := time.Date(2026, 11, 28, 10, 40, 0, 0, time.UTC)
	srv := archiveStand(t, now)
	srv.Store("archive", "events/source=inner/2026/11/28/a.log.gz", []byte("a"), now.Add(-35*time.Minute), nil)
	r := newRecipients()
	ds := archive.DataSet("lab")
	first := archivebucket.Runs(archivebucket.ScopeWindow, time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC))
	key, _ := ds.ObjectKey(first[0], repository.PartName(0))
	c := archiveCopier(t, srv, r, now)
	w, client := withEarlierWrite(t, srv, "b-r397", key, []byte("age-encryption.org/v1\nan earlier attempt"))
	c.Store = client
	var logs bytes.Buffer
	c.Log = slog.New(slog.NewTextHandler(&logs, nil))
	res, err := c.Once(context.Background())
	if !w.happened || err != nil || res.Failed != 0 {
		t.Fatalf("the batch goes on under another run: %+v %v\n%s", res, err, logs.String())
	}
	dir, _ := ds.BackupDir(first[1])
	if srv.Object("b-r397", dir+repository.ManifestName) == nil || !strings.Contains(logs.String(), "leftover") {
		t.Fatalf("the window's backup takes the next run and the leftover is logged: %v\n%s", srv.Keys("b-r397"), logs.String())
	}
}

// A copy streams each object from its source into its copy, under the checksum the source stored it with, or one the
// copier reads it once for when the source keeps none: no object is held whole, so many copies run at once.
func TestACopyStreamsEachObjectUnderItsChecksum(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		srv := stand(t)
		srv.NoChecksumMode = !keeps
		backup(t, srv, "20261124t040000z", true)
		if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
			t.Fatal(err)
		}
		if srv.StreamedPuts == 0 {
			t.Fatalf("checksums kept %v: no copy was streamed", keeps)
		}
		for _, k := range srv.Keys("a-r30") {
			if o := srv.Object("b-r30", k); o == nil || !bytes.Equal(o.Body, srv.Object("a-r30", k).Body) {
				t.Fatalf("checksums kept %v: %s was not copied whole", keeps, k)
			}
		}
	}
}
