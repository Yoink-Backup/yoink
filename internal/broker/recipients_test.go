package broker_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

type accounts map[string]string // token => namespace/ServiceAccount

func (a accounts) Review(_ context.Context, token string) (string, string, error) {
	who, ok := a[token]
	if !ok {
		return "", "", errors.New("unknown token")
	}
	ns, sa, _ := cut(who)
	return ns, sa, nil
}

func cut(s string) (string, string, bool) {
	for i := range s {
		if s[i] == '/' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}

func TestTheCopierGetsANamespacesRecipientsAndNothingElseDoes(t *testing.T) {
	dir := t.TempDir()
	master := []byte(rand.Text() + rand.Text())
	_ = os.WriteFile(filepath.Join(dir, "master"), append(master, '\n'), 0o600)
	escrow, _ := age.GenerateX25519Identity()
	s := &broker.Server{
		Config: broker.Config{
			Cluster: "lab", Escrow: []string{escrow.Recipient().String()}, MasterFile: filepath.Join(dir, "master"),
			Copier: "backup/backup-copier",
		},
		Reviewer: accounts{"copier": "backup/backup-copier", "worker": "logs/backup-worker"},
		Now:      time.Now, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	reg := &metrics.Registry{}
	s.Register(reg)
	srv := httptest.NewServer(s.Handler(reg))
	defer srv.Close()
	client := func(token string) *broker.RecipientsClient {
		f := filepath.Join(t.TempDir(), "token")
		_ = os.WriteFile(f, []byte(token+"\n"), 0o600)
		return &broker.RecipientsClient{URL: srv.URL, TokenFile: f, HTTP: srv.Client()}
	}
	got, err := client("copier").Recipients(context.Background(), "logs")
	if err != nil {
		t.Fatal(err)
	}
	ns, _ := repository.NamespaceIdentity(master, "lab", "logs")
	if len(got) != 2 || got[0] != escrow.Recipient().String() || got[1] != ns.Recipient().String() {
		t.Fatalf("recipients %v", got)
	}
	if _, err := client("worker").Recipients(context.Background(), "logs"); err == nil {
		t.Fatal("a worker is not the copier")
	}
	if _, err := client("nobody").Recipients(context.Background(), "logs"); err == nil {
		t.Fatal("an unknown token gets nothing")
	}
	if _, err := client("copier").Recipients(context.Background(), "Not A Namespace"); err == nil {
		t.Fatal("a namespace must be a Kubernetes name")
	}
}
