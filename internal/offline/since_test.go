package offline_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// addDelta writes a delta point of a chained procedure at region-a: its payload and a manifest that records where it
// starts and ends.
func addDelta(t *testing.T, f *fixture, run, from, to string) {
	t.Helper()
	ctx := context.Background()
	c := f.srv.Client("region-a", "writer")
	recipients, _ := repository.ParseRecipients([]string{f.escrow.Recipient().String()})
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := ds.ObjectKey(run, name)
		return c.Put(ctx, "repo-region-a", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
	}
	payload, err := repository.Write(ctx, bytes.NewReader([]byte("delta "+run)), recipients, upload, 2048, repository.PointArchive)
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "T2", Recipients: []string{f.escrow.Recipient().String()},
		Payload: payload, Checks: map[string]string{repository.ChainFromCheck: from, repository.ChainToCheck: to}}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
}

func since(t *testing.T, f *fixture, dir, date string) int {
	t.Helper()
	return offline.Main(context.Background(), withStores([]string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir, "--since", date}), f.env)
}

func TestARestoreSinceADateWritesEveryPointFromItOldestFirst(t *testing.T) {
	f := setup(t)
	addDelta(t, f, "20261125t040000z", "", "100")
	addDelta(t, f, "20261126t040000z", "100", "200")
	addDelta(t, f, "20261127t040000z", "200", "300")
	dir := t.TempDir()
	if code := since(t, f, dir, "2026-11-25T00:00:00Z"); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	for _, run := range []string{"20261125t040000z", "20261126t040000z", "20261127t040000z"} {
		got, err := os.ReadFile(filepath.Join(dir, "steel-web-app-web-app-postgresql-"+run+".tar"))
		if err != nil || string(got) != "delta "+run {
			t.Fatalf("%s: %v", run, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "steel-web-app-web-app-postgresql-20261124t040000z.tar")); err == nil {
		t.Fatal("a point before the date was written")
	}
	out := f.out.String()
	if i, j := strings.Index(out, "20261125t040000z"), strings.Index(out, "20261127t040000z"); i < 0 || j < i {
		t.Fatalf("the points are written oldest first: %s", out)
	}
}

func TestARestoreSinceADateRefusesAChainWithAGapAndWritesNothing(t *testing.T) {
	f := setup(t)
	addDelta(t, f, "20261125t040000z", "", "100")
	addDelta(t, f, "20261126t040000z", "150", "200")
	dir := t.TempDir()
	if code := since(t, f, dir, "2026-11-25T00:00:00Z"); code == 0 || !strings.Contains(f.errOut.String(), "starts at 150") || !strings.Contains(f.errOut.String(), "ends at 100") {
		t.Fatalf("a gap must fail: exit %d: %s", code, f.errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a refused chain writes nothing: %v", entries)
	}
}

// The first point of a chain, or the oldest a retention kept, starts where its capture said, with no point before it.
func TestARestoreSinceADateTakesAChainWhoseFirstPointStartsLater(t *testing.T) {
	f := setup(t)
	addDelta(t, f, "20261125t040000z", "2026-11-24T23:59:59Z", "100")
	addDelta(t, f, "20261126t040000z", "100", "200")
	dir := t.TempDir()
	if code := since(t, f, dir, "2026-11-25T00:00:00Z"); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	for _, run := range []string{"20261125t040000z", "20261126t040000z"} {
		if _, err := os.Stat(filepath.Join(dir, "steel-web-app-web-app-postgresql-"+run+".tar")); err != nil {
			t.Fatalf("%s: %v", run, err)
		}
	}
}
