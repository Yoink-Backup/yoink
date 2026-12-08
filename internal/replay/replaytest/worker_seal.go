package replaytest

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// Repository names the buckets of one region that a seal writes: the backups', the objects' and the records'
// repositories.
type Repository struct {
	Region, Backups, Objects, Records string
}

// WriterKey is the key of srv that SealAsWorker writes with: it needs put, get and list on the repository's buckets and
// get by version on its objects repository.
const WriterKey = "writer"

// SealAsWorker seals a captured point of ds as the platform's seal Job does, with worker.Job.Seal through an
// in-process broker: every file of the point as chunks in the objects repository, the encrypted tar of the catalog,
// the indexes and the evidence, then the manifest, all encrypted to recipient. It returns the point's run.
func SealAsWorker(t *testing.T, srv *s3test.Server, repo Repository, ds repository.DataSet, catalog []byte, captured replay.Captured, recipient string) string {
	t.Helper()
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(keys, repo.Region, "access_key"), WriterKey)
	write(filepath.Join(keys, repo.Region, "secret_key"), srv.Secrets[WriterKey])
	master := make([]byte, 32)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "master"), base64.RawURLEncoding.EncodeToString(master))
	const backup, token = "seal", "seal-token"
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := &broker.Server{
		Config: broker.Config{
			Cluster: ds.Cluster, Region: repo.Region, Site: repo.Region,
			BackupBucket: repo.Backups, ObjectBucket: repo.Objects, RecordBucket: repo.Records,
			Escrow: []string{recipient}, KeyDir: keys, MasterFile: filepath.Join(dir, "master"),
			UploadFor: 15 * time.Minute, ReadFor: time.Hour, PartSize: 1 << 20,
		},
		Reviewer: sealReviewer{token: ds.Namespace + "/" + broker.SealWorker},
		Sealable: sealableRun{namespace: ds.Namespace, dataSet: ds.Name, backup: backup},
		Now:      time.Now,
		Open: func(bucket string, creds store.Credentials) (store.Store, error) {
			c := srv.Client(repo.Region, creds.AccessKey)
			c.Creds = creds
			return c.Bucket(bucket), nil
		},
		Log: discard,
	}
	reg := &metrics.Registry{}
	b.Register(reg)
	api := httptest.NewServer(b.Handler(reg))
	t.Cleanup(api.Close)
	write(filepath.Join(dir, "token"), token)
	job := &worker.Job{
		Broker:  &broker.Client{URL: api.URL, TokenFile: filepath.Join(dir, "token"), HTTP: api.Client()},
		HTTP:    srv.Server.Client(),
		DataSet: ds.Name, Tier: "standard", Interval: 24 * time.Hour, Version: "test", Now: time.Now, Log: discard,
	}
	sealed, err := job.Seal(t.Context(), worker.SealInput{Backup: backup, Point: captured.Dir, Catalog: catalog, Evidence: captured.Evidence, Outputs: captured.Outputs})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return sealed.Run
}

// sealReviewer knows the one seal Job's token.
type sealReviewer map[string]string

func (r sealReviewer) Review(_ context.Context, token string) (string, string, error) {
	who, ok := r[token]
	if !ok {
		return "", "", errors.New("unknown token")
	}
	ns, sa, _ := strings.Cut(who, "/")
	return ns, sa, nil
}

// sealableRun is the one captured run the seal Job may write.
type sealableRun struct{ namespace, dataSet, backup string }

func (s sealableRun) Sealable(_ context.Context, namespace, dataSet, backup string) error {
	if namespace != s.namespace || dataSet != s.dataSet || (backup != "" && backup != s.backup) {
		return errors.New("no captured run")
	}
	return nil
}
