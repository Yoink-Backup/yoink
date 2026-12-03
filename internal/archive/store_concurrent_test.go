package archive_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type blockedMetadata struct {
	store.Store
	release chan struct{}
	started atomic.Int32
}

func (s *blockedMetadata) List(context.Context, string) ([]store.Object, error) {
	return []store.Object{{Key: "e.json"}, {Key: "log.age"}, {Key: "gone.json"}, {Key: "d.json"}, {Key: "c.json"}, {Key: "b.json"}, {Key: "a.json"}}, nil
}

func (s *blockedMetadata) Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error) {
	s.started.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
	}
	if key == "gone.json" {
		return nil, &store.Error{Status: http.StatusNotFound}
	}
	name, ok := strings.CutSuffix(key, ".json")
	if !ok {
		return nil, fmt.Errorf("read log body %q", key)
	}
	return fmt.Appendf(nil, `{"metadata":{"namespace":"shop","name":%q}}`, name), nil
}

func TestListOverlapsFourMetadataReadsAndSkipsVanishedLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &blockedMetadata{release: make(chan struct{})}
		logs := archive.Store{Open: func() (store.Store, error) { return backend, nil }}
		var items []archive.StepLog
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			items, err = logs.List(t.Context(), "shop")
		}()
		synctest.Wait()
		started := backend.started.Load()
		close(backend.release)
		<-done
		if err != nil {
			t.Fatal(err)
		}
		if started != 4 {
			t.Errorf("metadata reads before the first response = %d, want 4", started)
		}
		var names []string
		for _, item := range items {
			names = append(names, item.Name)
		}
		if !slices.Equal(names, []string{"a", "b", "c", "d", "e"}) {
			t.Errorf("listed logs = %v", names)
		}
	})
}
