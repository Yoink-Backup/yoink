package offline_test

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var ds = repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}

type fixture struct {
	srv    *s3test.Server
	escrow *age.X25519Identity
	plain  []byte
	out    *bytes.Buffer
	errOut *bytes.Buffer
	env    *offline.Env
}

func setup(t *testing.T) *fixture { return setupFormat(t, repository.PointArchive) }

// setupFormat writes the two runs with a payload of the given format.
func setupFormat(t *testing.T, format string) *fixture { return setupRecipients(t, format) }

// setupRecipients writes the two runs with a payload of the given format, encrypted to the escrowed key and to the
// further recipients.
func setupRecipients(t *testing.T, format string, extra ...string) *fixture {
	t.Helper()
	escrow, _ := age.GenerateX25519Identity()
	srv := s3test.New(map[string]string{"restore": "one-day", "writer": "w"})
	t.Cleanup(srv.Close)
	for _, region := range []string{"region-a", "region-b"} {
		srv.AddBucket("repo-"+region, region, 30, map[string][]string{
			"writer": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List},
		})
		// the objects repository, where the objects that bucket runs reference lie
		srv.AddBucket("objects-"+region, region, 60, map[string][]string{
			"writer": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List, s3test.ListVersions, s3test.GetVersion},
		})
	}
	plain := bytes.Repeat([]byte("PGDMP custom format "), 300)
	all := append([]string{escrow.Recipient().String()}, extra...)
	recipients, _ := repository.ParseRecipients(all)
	ctx := context.Background()
	for _, region := range []string{"region-a", "region-b"} {
		c := srv.Client(region, "writer")
		for _, run := range []string{"20261123t040000z", "20261124t040000z"} {
			upload := func(ctx context.Context, name string, body []byte) error {
				key, _ := ds.ObjectKey(run, name)
				return c.Put(ctx, "repo-"+region, key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)})
			}
			payload, err := repository.Write(ctx, bytes.NewReader(plain), recipients, upload, 2048, format)
			if err != nil {
				t.Fatal(err)
			}
			m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "T2", Recipients: all,
				Payload: payload}
			if err := repository.Commit(ctx, m, upload); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := &fixture{srv: srv, escrow: escrow, plain: plain, out: &bytes.Buffer{}, errOut: &bytes.Buffer{}}
	f.env = &offline.Env{
		In: strings.NewReader(""), Out: f.out, Err: f.errOut, Version: "test",
		Now:  func() time.Time { return time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC) },
		Open: s3Open(srv, nil),
		Secret: func(prompt string) (string, error) {
			if strings.HasPrefix(prompt, "escrowed") {
				return escrow.String(), nil
			}
			return "", nil
		},
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": "one-day"}[k]
		},
	}
	return f
}

func TestStatusListsTheNewestBackupOfEachDataSetPerBucket(t *testing.T) {
	f := setup(t)
	code := offline.Main(context.Background(), withStores([]string{"status", "--bucket", "region-a/repo-region-a", "--bucket", "region-b/repo-region-b"}), f.env)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	lines := strings.Split(strings.TrimSpace(f.out.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "web-app/web-app-postgresql") || !strings.Contains(lines[1], "region-a") ||
		!strings.Contains(lines[2], "region-b") || !strings.Contains(lines[1], "2026-11-24T04:00:00Z") || !strings.Contains(lines[1], "6h0m0s") {
		t.Fatalf("%s", f.out)
	}
	if strings.Contains(f.out.String()+f.errOut.String(), "one-day") {
		t.Fatal("the secret was printed")
	}
}

func TestRestoreWritesTheNewestBackupDecryptedWithTheEscrowedKeyFromEitherRegion(t *testing.T) {
	for _, region := range []string{"region-a", "region-b"} {
		f := setup(t)
		dir := t.TempDir()
		code := offline.Main(context.Background(), withStores([]string{"restore", "web-app/web-app-postgresql", "--bucket", region + "/repo-" + region, "--to", dir}), f.env)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", region, code, f.errOut)
		}
		got, err := os.ReadFile(filepath.Join(dir, "steel-web-app-web-app-postgresql-20261124t040000z.tar"))
		if err != nil || !bytes.Equal(got, f.plain) {
			t.Fatalf("%s: %v", region, err)
		}
		if info, _ := os.Stat(filepath.Join(dir, "steel-web-app-web-app-postgresql-20261124t040000z.tar")); info.Mode().Perm() != 0o600 {
			t.Fatalf("the dump is readable by others: %v", info.Mode())
		}
		if !strings.Contains(f.out.String(), "point/ holds the captured files") {
			t.Fatal(f.out.String())
		}
		// the same again: nothing is overwritten
		if code := offline.Main(context.Background(), withStores([]string{"restore", "web-app/web-app-postgresql", "--bucket", region + "/repo-" + region, "--to", dir}), f.env); code != 1 {
			t.Fatalf("a second restore into the same directory: exit %d", code)
		}
	}
}

func TestRestoreAtATimeTakesTheNewestBackupBeforeIt(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir, "--at", "2026-11-23T12:00:00Z"}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "steel-web-app-web-app-postgresql-20261123t040000z.tar")); err != nil {
		t.Fatal(err)
	}
}

func TestARestoreThatFailsLeavesNothingAndCanRunAgain(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	key := "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00001.age"
	good := f.srv.Object("repo-region-a", key).Body
	f.srv.Object("repo-region-a", key).Body = append([]byte(nil), good[:len(good)-1]...)
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 1 || !strings.Contains(f.errOut.String(), "does not match") {
		t.Fatalf("a part that does not match its manifest: exit %d: %s", code, f.errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
	f.srv.Object("repo-region-a", key).Body = good
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 0 {
		t.Fatalf("the same restore again: exit %d: %s", code, f.errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("written: %v", entries)
	}
}

func TestRestoreWithAnotherKeyWritesNothing(t *testing.T) {
	f := setup(t)
	other, _ := age.GenerateX25519Identity()
	keyFile := filepath.Join(t.TempDir(), "key.txt")
	_ = os.WriteFile(keyFile, []byte(other.String()+"\n"), 0o600)
	dir := t.TempDir()
	code := offline.Main(context.Background(), withStores([]string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a", "--to", dir, "--identity", keyFile}), f.env)
	if code != 1 || !strings.Contains(f.errOut.String(), "not encrypted to this key") {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("written: %v", entries)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	f := setup(t)
	for _, args := range [][]string{{"status"}, {"restore", "x"}, {"backup"}, {"status", "--bucket", "nobucket"}} {
		if code := offline.Main(context.Background(), withStores(args), f.env); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
}

// The key is the operator's, used as it is: the program adds nothing to it, and a bucket is only <region>/<bucket>.
func TestTheKeyIsUsedAsItIsAndABucketIsOnlyItsRegionAndName(t *testing.T) {
	f := setup(t)
	var used []string
	open := f.env.Open
	f.env.Open = func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
		used = append(used, creds.AccessKey)
		return open(spec, creds)
	}
	dir := t.TempDir()
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-b/repo-region-b", "--to", dir}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	if len(used) != 1 || used[0] != "restore" {
		t.Fatalf("keys %v", used)
	}
	f.errOut.Reset()
	args = []string{"status", "--bucket", "region-b/repo-region-b@other"}
	if code := offline.Main(context.Background(), withStores(args), f.env); code != 2 || !strings.Contains(f.errOut.String(), "<region>/<bucket>") {
		t.Fatalf("a bucket that names more than its region and name: exit %d: %s", code, f.errOut)
	}
}

func TestRestorePinsRunAcrossSitesBeforeReadingPayload(t *testing.T) {
	f := setup(t)
	run := "20261123t040000z"
	dir, _ := ds.BackupDir(run)
	for _, name := range []string{"manifest.json", "data/00000.age", "data/00001.age", "data/00002.age"} {
		f.srv.Object("repo-region-b", dir+name).Body = append([]byte(nil), f.srv.Object("repo-region-a", dir+name).Body...)
	}
	f.srv.Delete("repo-region-a", dir+"data/00001.age")
	target := t.TempDir()
	args := []string{"restore", ds.String(), "--cluster", ds.Cluster, "--run", run, "--bucket", "region-a/repo-region-a", "--bucket", "region-b/repo-region-b", "--to", target}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 0 {
		t.Fatalf("same-point recovery returned %d: %s", code, f.errOut)
	}
	data, err := os.ReadFile(filepath.Join(target, "steel-web-app-web-app-postgresql-"+run+".tar"))
	if err != nil || !bytes.Equal(data, f.plain) || !strings.Contains(f.out.String(), "region-b/repo-region-b") {
		t.Fatalf("did not recover the selected copy: %v, %s", err, f.out)
	}
	f.srv.Delete("repo-region-b", dir+"data/00001.age")
	args[len(args)-1] = t.TempDir()
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 1 {
		t.Fatalf("unreadable pinned point returned %d", code)
	}
	entries, err := os.ReadDir(args[len(args)-1])
	if err != nil || len(entries) != 0 {
		t.Fatalf("failed recovery left output: %v, %v", entries, err)
	}
}

func TestRestoreRejectsConflictingManifestsForOneRun(t *testing.T) {
	f := setup(t) // Each site independently encrypted its captures and has different manifest bytes.
	target := t.TempDir()
	args := []string{"restore", ds.String(), "--bucket", "region-a/repo-region-a", "--bucket", "region-b/repo-region-b", "--to", target}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 1 || !strings.Contains(f.errOut.String(), "conflicting manifests") {
		t.Fatalf("conflicting manifests returned %d: %s", code, f.errOut)
	}
}

func TestRestoreReportsPartialCatalogAndUsesSurvivingRegion(t *testing.T) {
	f := setup(t)
	args := []string{"restore", ds.String(), "--cluster", ds.Cluster, "--bucket", "region-a/missing", "--bucket", "region-b/repo-region-b", "--to", t.TempDir()}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 0 || !strings.Contains(f.errOut.String(), "freshness") {
		t.Fatalf("partial catalog returned %d: %s", code, f.errOut)
	}
}

func TestRestoreSelectsNewestAcrossRepositories(t *testing.T) {
	f := setup(t)
	run := "20261124t040000z"
	key, _ := ds.ObjectKey(run, repository.ManifestName)
	f.srv.Delete("repo-region-a", key)
	target := t.TempDir()
	args := []string{"restore", ds.String(), "--bucket", "region-a/repo-region-a", "--bucket", "region-b/repo-region-b", "--to", target}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 0 {
		t.Fatalf("restore returned %d: %s", code, f.errOut)
	}
	if _, err := os.Stat(filepath.Join(target, "steel-web-app-web-app-postgresql-"+run+".tar")); err != nil {
		t.Fatalf("did not select the newer point present only at the second site: %v", err)
	}
}

func TestVerifyOnlyChecksAnExactRegionalCopyWithoutWritingPlaintext(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	t.Chdir(dir)
	args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-b/repo-region-b", "--run", "20261124t040000z", "--verify-only"}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 0 || !strings.Contains(f.out.String(), "from region-b/repo-region-b") {
		t.Fatalf("verify: %d, %s %s", code, f.out, f.errOut)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("verification created files: %v, %v", files, err)
	}
	if code := offline.Main(t.Context(), withStores(append(args, "--to", dir)), f.env); code != 2 {
		t.Fatalf("verify-only accepted an output directory: %d", code)
	}
	for _, key := range f.srv.Keys("repo-region-b") {
		if strings.HasSuffix(key, "/data/00001.age") {
			obj := f.srv.Object("repo-region-b", key)
			obj.Body = bytes.Repeat([]byte("x"), len(obj.Body))
		}
	}
	if code := offline.Main(t.Context(), withStores(args), f.env); code != 1 {
		t.Fatal("corrupt regional copy passed despite a healthy copy existing elsewhere")
	}
}

// withStores names the object storage of every region a --bucket of args names, as an operator does with --region-endpoint.
// s3Open opens a bucket of the stand-in srv as the s3 driver does, with the stand-in's clock and the key it is given;
// with at, also at the Spec's endpoint (a store profile's) and with that HTTP client.
func s3Open(srv *s3test.Server, at *http.Client) func(backend.Spec, store.Credentials) (store.Store, error) {
	return func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
		c := srv.Client(spec.Region, creds.AccessKey)
		c.Creds = creds
		if at != nil {
			a, err := s3.ParseAddress(spec.Endpoint, spec.PathStyle)
			if err != nil {
				return nil, err
			}
			c.Endpoint, c.HTTP = a.Bucket, at
		}
		return c.Bucket(spec.Bucket), nil
	}
}

func withStores(args []string) []string {
	seen := map[string]bool{}
	out := append([]string(nil), args...)
	for i, a := range args {
		if a != "--bucket" || i+1 == len(args) {
			continue
		}
		region, _, ok := strings.Cut(args[i+1], "/")
		if !ok || seen[region] {
			continue
		}
		seen[region] = true
		out = append(out, "--region-endpoint", region+"=https://s3."+region+".example.com")
	}
	return out
}

// The earlier engine's payload formats are retired with it: a point of one is refused, read or verified, and nothing
// is written.
func TestTheEarlierEnginesFormatsAreRefused(t *testing.T) {
	for _, format := range []string{"dump-of-an-earlier-engine", "tar-of-an-earlier-engine"} {
		for _, mode := range [][]string{{"--to", ""}, {"--verify-only"}} {
			f := setupFormat(t, format)
			args := []string{"restore", "web-app/web-app-postgresql", "--bucket", "region-a/repo-region-a"}
			dir := t.TempDir()
			if mode[0] == "--to" {
				args = append(args, "--to", dir)
			} else {
				args = append(args, mode...)
			}
			if code := offline.Main(context.Background(), withStores(args), f.env); code != 1 {
				t.Fatalf("%s %v: exit %d", format, mode, code)
			}
			if !strings.Contains(f.errOut.String(), "the earlier engine's payload format "+format) {
				t.Fatalf("%s %v: %s", format, mode, f.errOut)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("%s: wrote %d files", format, len(entries))
			}
		}
	}
}
