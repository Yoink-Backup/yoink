package copier

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// a writer that takes nothing until it is let go
type stalled struct{ go_ chan struct{} }

func (s stalled) Write(p []byte) (int, error) {
	<-s.go_
	return len(p), nil
}

func TestTheTarHoldsNoMoreVersionsThanItsFetchersWhileTheUploadLags(t *testing.T) {
	srv := s3test.New(map[string]string{"copier": "c"})
	t.Cleanup(srv.Close)
	srv.AddBucket("archive", "region-a", 0, map[string][]string{"copier": {s3test.GetVersion, s3test.ListVersions}})
	modified := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	for i := range 20 {
		srv.Store("archive", fmt.Sprintf("events/a/2026/11/28/%02d", i), make([]byte, 64<<10), modified, nil)
	}
	c := srv.Client("region-a", "copier")
	versions, err := c.ListVersions(context.Background(), "archive", "")
	if err != nil {
		t.Fatal(err)
	}
	before := srv.Count(http.MethodGet)
	w := stalled{make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		_, err := archiveTar(context.Background(), c.Bucket("archive"), "archive", versions, w)
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	// the writer has taken nothing yet: the one being written and at most fetchers read ahead
	if read := srv.Count(http.MethodGet) - before; read > fetchers+1 {
		t.Errorf("read %d versions ahead of a writer that took none", read)
	}
	close(w.go_)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if read := srv.Count(http.MethodGet) - before; read != len(versions) {
		t.Errorf("read %d of %d versions", read, len(versions))
	}
}
