package copier_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A large data set's manifest outgrows a few MiB long before the repository's bound: the copier copies every point whose
// manifest the repository accepts.
func TestAPointWithAManifestUpToTheRepositorysBoundIsCopied(t *testing.T) {
	srv := stand(t)
	backup(t, srv, "20261124t040000z", true)
	key, _ := ds.ObjectKey("20261124t040000z", repository.ManifestName)
	o := srv.Object("a-r30", key)
	o.Body = append(o.Body, bytes.Repeat([]byte(" "), 5<<20)...)
	srv.Store("a-r30", key, o.Body, o.LastModified, nil)
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil || res.Failed != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if got := srv.Object("b-r30", key); got == nil || !bytes.Equal(got.Body, o.Body) {
		t.Fatal("the manifest was not copied")
	}
}
