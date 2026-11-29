package offline_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// archiveBackup writes one backup of an archive bucket's data set, as the copier of earlier versions made them, into the
// second region's repository: a tar of the versions given, each with its source version in a PAX record, whose checks
// say how many it holds
func archiveBackup(t *testing.T, f *fixture, run string, objects int, claimed string) {
	t.Helper()
	archive := repository.DataSet{Cluster: "lab", Namespace: "logs", Name: "archive"}
	var tarball bytes.Buffer
	w := tar.NewWriter(&tarball)
	for i := range objects {
		body := strings.Repeat("e", i+1)
		h := &tar.Header{Typeflag: tar.TypeReg, Name: "events/source=inner/2026/11/28/" + string(rune('a'+i)), Size: int64(len(body)),
			Mode: 0o600, ModTime: time.Now(), Format: tar.FormatPAX, PAXRecords: map[string]string{archivebucket.VersionRecord: "v"}}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, body)
	}
	_ = w.Close()
	recipients, _ := repository.ParseRecipients([]string{f.escrow.Recipient().String()})
	c := f.srv.Client("region-b", "writer")
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := archive.ObjectKey(run, name)
		return c.Put(ctx, "repo-region-b", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	}
	payload, err := repository.Write(context.Background(), &tarball, recipients, upload, 2048, archivebucket.Format)
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: archivebucket.Kind, DataSet: archive, Run: run, Tier: "T2", Recipients: []string{f.escrow.Recipient().String()},
		Payload: payload, Checks: map[string]string{"objects": claimed}}
	if err := repository.Commit(context.Background(), m, upload); err != nil {
		t.Fatal(err)
	}
}

func TestAnArchiveBackupIsRestoredAsItsTarAndItsVersionsCounted(t *testing.T) {
	f := setup(t)
	archiveBackup(t, f, "20261128t100000z", 3, "3")
	dir := t.TempDir()
	args := []string{"restore", "logs/archive", "--bucket", "region-b/repo-region-b", "--run", "20261128t100000z"}
	if code := offline.Main(context.Background(), withStores(append(args, "--to", dir)), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "lab-logs-archive-20261128t100000z.tar")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.out.String(), "3 versions of the archive bucket") || !strings.Contains(f.out.String(), archivebucket.VersionRecord) {
		t.Fatalf("%s", f.out)
	}
	f.out.Reset()
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code != 0 || !strings.Contains(f.out.String(), "3 versions of the archive bucket") {
		t.Fatalf("verify: exit %d: %s %s", code, f.out, f.errOut)
	}
}

func TestAnArchiveBackupWithOtherVersionsThanItsManifestSaysFails(t *testing.T) {
	f := setup(t)
	archiveBackup(t, f, "20261128t100000z", 2, "3")
	args := []string{"restore", "logs/archive", "--bucket", "region-b/repo-region-b", "--run", "20261128t100000z"}
	if code := offline.Main(context.Background(), withStores(append(args, "--verify-only")), f.env); code != 1 {
		t.Fatalf("verify: exit %d: %s", code, f.out)
	}
	dir := t.TempDir()
	if code := offline.Main(context.Background(), withStores(append(args, "--to", dir)), f.env); code != 1 {
		t.Fatalf("restore: exit %d: %s", code, f.out)
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("a failed restore left %v", files)
	}
}
