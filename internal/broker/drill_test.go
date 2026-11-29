package broker_test

import (
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestTheDrillGetsTheKeyAndARecordGrantOfItsArchiveBucketsOnly(t *testing.T) {
	dir := t.TempDir()
	master := []byte(rand.Text() + rand.Text())
	_ = os.WriteFile(filepath.Join(dir, "master"), append(master, '\n'), 0o600)
	keys := filepath.Join(dir, "writer")
	_ = os.MkdirAll(filepath.Join(keys, "region-a"), 0o700) // the writer key of the broker's region
	_ = os.WriteFile(filepath.Join(keys, "region-a", "access_key"), []byte("writer\n"), 0o600)
	_ = os.WriteFile(filepath.Join(keys, "region-a", "secret_key"), []byte("w\n"), 0o600)
	storage := s3test.New(map[string]string{"writer": "w"})
	defer storage.Close()
	storage.AddBucket("records", "region-a", 730, map[string][]string{"writer": {s3test.Put}})
	escrow, _ := age.GenerateX25519Identity()
	now := time.Now().UTC()
	s := &broker.Server{
		Config: broker.Config{
			Cluster: "lab", Region: "region-a", Site: "region-a", RecordBucket: "records", Escrow: []string{escrow.Recipient().String()},
			KeyDir: keys, MasterFile: filepath.Join(dir, "master"), UploadFor: 15 * time.Minute,
			Drill: "backup/backup-drill", DrillDataSets: []string{"logs/archive"},
		},
		Reviewer: accounts{"drill": "backup/backup-drill", "copier": "backup/backup-copier"},
		Now:      func() time.Time { return now },
		Open: func(bucket string, creds store.Credentials) (store.Store, error) {
			c := storage.Client("region-a", creds.AccessKey)
			c.Creds = creds
			return c.Bucket(bucket), nil
		},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reg := &metrics.Registry{}
	s.Register(reg)
	srv := httptest.NewServer(s.Handler(reg))
	defer srv.Close()
	client := func(token string) *broker.DrillClient {
		f := filepath.Join(t.TempDir(), "token")
		_ = os.WriteFile(f, []byte(token), 0o600)
		return &broker.DrillClient{URL: srv.URL, TokenFile: f, HTTP: srv.Client()}
	}
	ctx := context.Background()
	id, err := client("drill").Identity(ctx, "logs", "archive")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := repository.NamespaceIdentity(master, "lab", "logs")
	if id.String() != want.String() {
		t.Fatal("the drill gets the namespace's key")
	}
	run := repository.NewRun(now)
	body := []byte(`{"result":"PASS"}`)
	g, err := client("drill").Record(ctx, "logs", "archive", run, store.Checksum(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := store.Send(ctx, storage.Server.Client(), g, body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("record upload: %v %v", resp, err)
	}
	key, _ := repository.DataSet{Cluster: "lab", Namespace: "logs", Name: "archive"}.RecordKey("drill", run)
	if storage.Object("records", key) == nil {
		t.Fatalf("no record at %s: %v", key, storage.Keys("records"))
	}
	for name, call := range map[string]func() error{
		"another data set": func() error { _, err := client("drill").Identity(ctx, "logs", "other"); return err },
		"another account":  func() error { _, err := client("copier").Identity(ctx, "logs", "archive"); return err },
		"an old run": func() error {
			_, err := client("drill").Record(ctx, "logs", "archive", repository.NewRun(now.Add(-48*time.Hour)), store.Checksum(body))
			return err
		},
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "40") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
