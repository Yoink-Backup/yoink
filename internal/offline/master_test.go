package offline_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

const testMaster = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// setupMaster writes the fixture's runs encrypted also to the namespace key that steel's restore master derives, as the
// platform's broker writes every point, and returns the master's file. The escrowed key is never asked for.
func setupMaster(t *testing.T) (*fixture, string) {
	t.Helper()
	id, err := repository.NamespaceIdentity([]byte(testMaster), ds.Cluster, ds.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	f := setupRecipients(t, repository.PointArchive, id.Recipient().String())
	f.env.Secret = func(prompt string) (string, error) { return "", errors.New("asked for " + prompt) }
	file := filepath.Join(t.TempDir(), "master")
	if err := os.WriteFile(file, []byte(testMaster+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, file
}

func TestRestoreWithTheRestoreMasterDecryptsWithTheNamespaceKey(t *testing.T) {
	f, master := setupMaster(t)
	dir := t.TempDir()
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir, "--master", master}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	got, err := os.ReadFile(filepath.Join(dir, "steel-web-app-web-app-postgresql-20261124t040000z.tar"))
	if err != nil || !bytes.Equal(got, f.plain) {
		t.Fatalf("restored: %v", err)
	}
	if strings.Contains(f.out.String()+f.errOut.String(), testMaster) {
		t.Fatal("the master was printed")
	}
}

func TestRestoreWithTheMasterOfAnotherClusterWritesNothing(t *testing.T) {
	f, _ := setupMaster(t)
	other := filepath.Join(t.TempDir(), "master")
	_ = os.WriteFile(other, []byte(strings.Repeat("f", 64)), 0o600)
	dir := t.TempDir()
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir, "--master", other}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 1 || !strings.Contains(f.errOut.String(), "not encrypted to this key") {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("written: %v", entries)
	}
}

func TestRestoreTakesEitherTheEscrowedKeyOrTheMaster(t *testing.T) {
	f, master := setupMaster(t)
	key := filepath.Join(t.TempDir(), "key")
	_ = os.WriteFile(key, []byte(f.escrow.String()), 0o600)
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", t.TempDir(), "--master", master, "--identity", key}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 2 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
}

func TestASwitchoverFetchesItsPointWithTheRestoreMaster(t *testing.T) {
	f, master := setupMaster(t)
	stores := withStores([]string{"--bucket", "region-a/repo-region-a"})
	point, err := f.env.FetchPoint(context.Background(), stores, "", master, ds.Cluster, "web-app/web-app-postgresql", t.TempDir())
	if err != nil {
		t.Fatalf("%v: %s", err, f.errOut)
	}
	if got, err := os.ReadFile(point); err != nil || !bytes.Equal(got, f.plain) {
		t.Fatalf("fetched %s: %v", point, err)
	}
}
