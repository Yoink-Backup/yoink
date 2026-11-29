package offline_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
)

// A snapshot repository's point, which the copier of earlier versions made, is a bucket index of kind
// snapshot-repository: it restores file by file with the escrowed key, each file at its key, as the repository's writer
// reads it.
func TestASnapshotRepositorysPointIsRestoredFileByFileWithTheEscrowedKey(t *testing.T) {
	f := setup(t)
	files := map[string]string{"repo/index-1": "generation 1", "repo/indices/x/0/__a": "segment a", "repo/index.latest": "1"}
	bucketRunOf(t, f, "region-b", "snapshot-repository", files)
	dir := t.TempDir()
	args := withStores([]string{"restore", "gitlab/lfs", "--bucket", "region-b/repo-region-b", "--object-bucket", "region-b/objects-region-b", "--to", dir})
	if code := offline.Main(context.Background(), args, f.env); code != 0 {
		t.Fatalf("exit %d: %s %s", code, f.out, f.errOut)
	}
	base := filepath.Join(dir, "inner-gitlab-lfs-20261126t040000z.objects")
	for k, v := range files {
		got, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(k)))
		if err != nil || string(got) != v {
			t.Errorf("%s: %q %v", k, got, err)
		}
	}
}
