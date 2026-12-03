package archive_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type pauseBodyWrite struct {
	store.Store
	store.Remover
	beforeBody func()
}

func (s pauseBodyWrite) Put(ctx context.Context, key string, data []byte, ifAbsent bool) (string, error) {
	if strings.HasSuffix(key, ".age") {
		s.beforeBody()
	}
	return s.Store.Put(ctx, key, data, ifAbsent)
}

func TestLosingStepLogCreateCannotReplaceWinningBody(t *testing.T) {
	logs, srv := archivetest.Store(t)
	slow := logs
	slow.Open = func() (store.Store, error) {
		backend, err := logs.Open()
		if err != nil {
			return nil, err
		}
		return pauseBodyWrite{backend, backend.(store.Remover), func() {
			if err := logs.Put(t.Context(), archivetest.StepLog("shop", "run", "capture", "pod", "winner")); err != nil {
				t.Fatal(err)
			}
		}}, nil
	}
	loser := archivetest.StepLog("shop", "run", "capture", "pod", "late writer")
	if err := slow.Put(t.Context(), loser); !errors.Is(err, archive.ErrExists) {
		t.Fatalf("losing create: %v", err)
	}
	got, err := logs.Get(t.Context(), loser.Namespace, loser.Name)
	if err != nil {
		t.Fatal(err)
	}
	if got.Log != "winner" || got.Spec.Bytes != int64(len(got.Log)) {
		t.Errorf("kept %d bytes of metadata and log %q", got.Spec.Bytes, got.Log)
	}
	if keys := srv.Keys(archivetest.Bucket); len(keys) != 2 {
		t.Errorf("objects after competing creates: %v", keys)
	}
}

type loseMetadataResponse struct {
	store.Store
	err error
}

func (s loseMetadataResponse) Put(ctx context.Context, key string, data []byte, ifAbsent bool) (string, error) {
	version, err := s.Store.Put(ctx, key, data, ifAbsent)
	if err == nil && strings.HasSuffix(key, ".json") {
		return "", s.err
	}
	return version, err
}

func TestStepLogSurvivesLostMetadataWriteResponse(t *testing.T) {
	logs, _ := archivetest.Store(t)
	open := logs.Open
	lost := errors.New("response lost")
	logs.Open = func() (store.Store, error) {
		backend, err := open()
		return loseMetadataResponse{backend, lost}, err
	}
	log := archivetest.StepLog("shop", "run", "capture", "pod", "kept")
	if err := logs.Put(t.Context(), log); !errors.Is(err, lost) {
		t.Fatalf("create: %v", err)
	}
	if err := logs.Put(t.Context(), log); !errors.Is(err, archive.ErrExists) {
		t.Fatalf("retry: %v", err)
	}
	got, err := logs.Get(t.Context(), log.Namespace, log.Name)
	if err != nil || got.Log != log.Log {
		t.Fatalf("read after retry: %+v, %v", got, err)
	}
}
