package offline_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type escrowAndNamespace struct{ escrow, namespace *age.X25519Identity }

func (r escrowAndNamespace) Recipients(context.Context, string) ([]string, error) {
	return []string{r.escrow.Recipient().String(), r.namespace.Recipient().String()}, nil
}

func TestASnapshotRepositorysCopyIsRestoredFileByFileWithTheEscrowedKey(t *testing.T) {
	f := setup(t)
	f.srv.AddBucket("snaps", "region-a", 30, map[string][]string{"writer": {s3test.List, s3test.ListVersions, s3test.Get, s3test.GetVersion}})
	when := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	files := map[string]string{"repo/index-1": "generation 1", "repo/indices/x/0/__a": "segment a", "repo/index.latest": "1"}
	for k, v := range files {
		f.srv.Store("snaps", k, []byte(v), when, nil)
	}
	namespace, _ := age.GenerateX25519Identity()
	spec := placementtest.Two("region-a", "region-b", map[string]placementtest.Stores{
		"r30": {A: "repo-region-a", B: "repo-region-b", Days: 30}, "r60": {A: "objects-region-a", B: "objects-region-b", Days: 60},
		"r730": {A: "records-region-a", Days: 730},
	}).Source("search", placementtest.Store{Bucket: "snaps", Days: 30}, "r30", placementtest.Store{})
	c := &copier.Copier{
		Platform: config.Platform{Cluster: "lab", SnapshotRepositories: []config.SnapshotRepository{
			{Namespace: "search", Name: "snapshots", Tier: "search", Prefix: "repo/", Latest: "index.latest"},
		}},
		Placement: placementtest.Read(t, spec),
		Store: func(_ string, st placement.Store) (store.Store, error) {
			return f.srv.Client(st.Region, "writer").Bucket(st.Bucket), nil
		},
		Recipients: escrowAndNamespace{f.escrow, namespace},
		Now:        func() time.Time { return when.Add(time.Hour) }, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	args := withStores([]string{"restore", "search/snapshots", "--cluster", "lab", "--bucket", "region-b/repo-region-b", "--object-bucket", "region-b/objects-region-b", "--to", dir})
	if code := offline.Main(context.Background(), args, f.env); code != 0 {
		t.Fatalf("exit %d: %s %s", code, f.out, f.errOut)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "lab-search-snapshots-*.objects"))
	if len(matches) != 1 {
		t.Fatalf("restored %v: %s", matches, f.out)
	}
	for k, v := range files {
		got, err := os.ReadFile(filepath.Join(matches[0], filepath.FromSlash(k)))
		if err != nil || string(got) != v {
			t.Errorf("%s: %q %v", k, got, err)
		}
	}
}
