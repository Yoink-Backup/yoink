package archiveserver

import (
	"context"
	"testing"
	"testing/synctest"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type endlessListing struct {
	store.Store
	release chan struct{}
}

func (s endlessListing) List(context.Context, string) ([]store.Object, error) {
	<-s.release
	return nil, nil
}

// A list that is still being read is answered with 429 and Retry-After, which clients follow on their own.
func TestAListStillBeingReadAsksTheClientToComeBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := endlessListing{release: make(chan struct{})}
		r := &RecoveryPointREST{Points: &archive.Points{Cluster: "lab", Repositories: []archive.Repository{{Bucket: "points"}},
			Open: func(_, _ string) (store.Store, error) { return s, nil }}}
		_, err := r.List(t.Context(), nil)
		if seconds, ok := apierrors.SuggestsClientDelay(err); !apierrors.IsTooManyRequests(err) || !ok || seconds <= 0 {
			t.Errorf("%v", err)
		}
		close(s.release)
		synctest.Wait()
	})
}
