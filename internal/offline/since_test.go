package offline_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"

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

func TestRestoreSinceReadsOnlyTheHistoryItsFirstPointNeeds(t *testing.T) {
	for _, tc := range []struct {
		name, from, damaged, wantRun string
	}{
		{"standalone point", "2026-11-24T00:00:00Z", "20261123t040000z", "20261124t040000z"},
		{"delta with intact predecessor", "2026-11-26T00:00:00Z", "20261124t040000z", "20261126t040000z"},
		{"delta with damaged predecessor", "2026-11-26T00:00:00Z", "20261125t040000z", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			addDelta(t, f, "20261125t040000z", "", "100")
			addDelta(t, f, "20261126t040000z", "100", "200")
			key, err := ds.ObjectKey(tc.damaged, repository.ManifestName)
			if err != nil {
				t.Fatal(err)
			}
			f.srv.Object("repo-region-a", key).Body = []byte("damaged manifest")
			dir := t.TempDir()
			code := since(t, f, dir, tc.from)
			if tc.wantRun == "" {
				files, err := os.ReadDir(dir)
				if code != 1 || !strings.Contains(f.errOut.String(), tc.damaged) || err != nil || len(files) != 0 {
					t.Fatalf("damaged predecessor: exit %d, %v, %v: %s", code, files, err, f.errOut)
				}
				return
			}
			if code != 0 {
				t.Fatalf("restore: exit %d: %s", code, f.errOut)
			}
			if _, err := os.Stat(filepath.Join(dir, "steel-web-app-web-app-postgresql-"+tc.wantRun+".tar")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestoreRejectsReversedWindowBeforeReadingStores(t *testing.T) {
	f := setup(t)
	args := withStores([]string{"restore", ds.String(), "--bucket", "region-a/repo-region-a", "--verify-only",
		"--since", "2026-11-24T05:00:01+01:00", "--at", "2026-11-24T04:00:00Z"})
	code := offline.Main(t.Context(), args, f.env)
	if code != 2 || !strings.Contains(f.errOut.String(), "--since") || !strings.Contains(f.errOut.String(), "--at") || f.srv.Requests["restore"] != 0 {
		t.Fatalf("reversed window: exit %d, %d store requests: %s", code, f.srv.Requests["restore"], f.errOut)
	}
}

func TestRestoreSinceNamesTheRunThatNeedsAnotherEscrowKey(t *testing.T) {
	f := setup(t)
	const first, rotated = "20261125t040000z", "20261126t040000z"
	addDelta(t, f, first, "", "100")
	key, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	f.escrow = key
	addDelta(t, f, rotated, "100", "200")
	dir := t.TempDir()
	// The fixture still supplies the original escrow key to the restore.
	if code := since(t, f, dir, "2026-11-25T04:00:00Z"); code != 1 || !strings.Contains(f.errOut.String(), rotated) ||
		!strings.Contains(f.errOut.String(), repository.Fingerprint(key.Recipient().String())) {
		t.Fatalf("key rotation: exit %d: %s", code, f.errOut)
	}
	f.env.Secret = func(string) (string, error) { return key.String(), nil }
	if code := since(t, f, dir, "2026-11-26T04:00:00Z"); code != 0 {
		t.Fatalf("resume: exit %d: %s", code, f.errOut)
	}
	for _, run := range []string{first, rotated} {
		got, err := os.ReadFile(filepath.Join(dir, "steel-web-app-web-app-postgresql-"+run+".tar"))
		if err != nil || string(got) != "delta "+run {
			t.Fatalf("restored run %s: %v", run, err)
		}
	}
}
