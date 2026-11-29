package repository_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var ds = repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}

func TestKeysStayInsideTheirDataSet(t *testing.T) {
	key, err := ds.ObjectKey("20261124t101500z", "data/00003.age")
	if err != nil || key != "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t101500z/data/00003.age" {
		t.Fatalf("%q %v", key, err)
	}
	record, err := ds.RecordKey("drill", "20261124t101500z")
	if err != nil || record != "steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t101500z.json" {
		t.Fatalf("%q %v", record, err)
	}
	for _, name := range []string{"../manifest.json", "data/1.age", "manifest.json/../x", "data/00001.age/x"} {
		if _, err := ds.ObjectKey("20261124t101500z", name); err == nil {
			t.Errorf("%q is accepted", name)
		}
	}
	for _, run := range []string{"2026-11-24", "../20261124t101500z", "20261124T101500Z"} {
		if _, err := ds.ObjectKey(run, "manifest.json"); err == nil {
			t.Errorf("run %q is accepted", run)
		}
	}
	for _, bad := range []repository.DataSet{{"steel", "a/b", "c"}, {"steel", "a", ".."}, {"", "a", "b"}, {"steel", "A", "b"}} {
		if _, err := bad.ObjectKey("20261124t101500z", "manifest.json"); err == nil {
			t.Errorf("data set %v is accepted", bad)
		}
	}
	if _, err := ds.RecordKey("other", "20261124t101500z"); err == nil {
		t.Error("an unknown record type is accepted")
	}
}

func TestTheCatalogHoldsOnlyBackupsWithAManifest(t *testing.T) {
	at := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	objects := []store.Object{
		{Key: "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/data/00000.age", Size: 10},
		{Key: "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t040000z/manifest.json", Size: 2, LastModified: at},
		{Key: "steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t080000z/data/00000.age", Size: 10},
		{Key: "steel/web-app/web-app-postgresql/backups/2026/11/23/20261124t000000z/manifest.json", Size: 2},
		{Key: "steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t050000z.json", Size: 2},
		{Key: "steel/web-app/web-app-postgresql/backups/2026/11/23/20261123t000000z/manifest.json", Size: 2},
	}
	got := repository.Catalog(objects)[ds]
	if len(got) != 2 || got[0].Run != "20261123t000000z" || got[1].Run != "20261124t040000z" || got[1].Size != 12 {
		t.Fatalf("%+v", got)
	}
	newest, ok := repository.Newest(got, time.Time{})
	if !ok || newest.Run != "20261124t040000z" {
		t.Fatalf("%+v", newest)
	}
	older, ok := repository.Newest(got, time.Date(2026, 11, 24, 3, 0, 0, 0, time.UTC))
	if !ok || older.Run != "20261123t000000z" {
		t.Fatalf("%+v", older)
	}
	if _, ok := repository.Newest(got, time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)); ok {
		t.Fatal("no backup before the first")
	}
}

func TestANamespaceKeyIsStableAndDiffersPerNamespaceAndCluster(t *testing.T) {
	master := bytes.Repeat([]byte{7}, 32)
	a, err := repository.NamespaceIdentity(master, "steel", "web-app")
	if err != nil {
		t.Fatal(err)
	}
	again, _ := repository.NamespaceIdentity(master, "steel", "web-app")
	other, _ := repository.NamespaceIdentity(master, "steel", "idp")
	cluster, _ := repository.NamespaceIdentity(master, "prod", "web-app")
	if a.String() != again.String() || a.String() == other.String() || a.String() == cluster.String() {
		t.Fatal("the derivation is not a function of the master, the cluster and the namespace")
	}
	// a fixed vector, so the derivation never changes unnoticed: a changed one makes every backup's namespace key unreadable
	if got := a.Recipient().String(); got != wantRecipient {
		t.Fatalf("the namespace recipient of the fixed master is %s", got)
	}
	if _, err := repository.NamespaceIdentity(master[:31], "steel", "web-app"); err == nil {
		t.Fatal("a short master is accepted")
	}
}

const wantRecipient = "age1c00dqjqvkjaqlhvqp76h8x7d68dkr2lws54fzg66wcasszn8jerq0tws92"

func roundTrip(t *testing.T, size int) {
	t.Helper()
	escrow, _ := age.GenerateX25519Identity()
	master := make([]byte, 32)
	_, _ = rand.Read(master)
	ns, _ := repository.NamespaceIdentity(master, ds.Cluster, ds.Namespace)
	recipients, err := repository.ParseRecipients([]string{escrow.Recipient().String(), ns.Recipient().String()})
	if err != nil {
		t.Fatal(err)
	}
	srv := s3test.New(map[string]string{"w": "s"})
	defer srv.Close()
	srv.AddBucket("repo", "region-a", 30, map[string][]string{"w": {s3test.Put, s3test.Get, s3test.List}})
	c := srv.Client("region-a", "w")
	ctx := context.Background()
	run := "20261124t101500z"
	upload := func(ctx context.Context, name string, body []byte) error {
		key, err := ds.ObjectKey(run, name)
		if err != nil {
			return err
		}
		return c.Put(ctx, "repo", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body), "If-None-Match": "*"})
	}
	plain := make([]byte, size)
	_, _ = rand.Read(plain)
	payload, err := repository.Write(ctx, bytes.NewReader(plain), recipients, upload, 1000, "pg_dump-custom")
	if err != nil {
		t.Fatal(err)
	}
	wantParts := max(1, (size+999)/1000)
	if len(payload.Parts) != wantParts {
		t.Fatalf("%d parts for %d bytes", len(payload.Parts), size)
	}
	m := &repository.Manifest{Kind: "postgres", DataSet: ds, Run: run, Tier: "T2", Recipients: []string{escrow.Recipient().String(), ns.Recipient().String()}, Payload: payload}
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
	backups := repository.Catalog(must(c.List(ctx, "repo", "steel/")))[ds]
	if len(backups) != 1 {
		t.Fatalf("%+v", backups)
	}
	get := repository.BucketGetter(c.Bucket("repo"), backups[0])
	read, err := repository.ReadManifest(must(get(ctx, repository.ManifestName)))
	if err != nil {
		t.Fatal(err)
	}
	if read.Format != repository.Format || read.DataSet != ds {
		t.Fatalf("%+v", read)
	}
	for name, id := range map[string]age.Identity{"escrow": escrow, "namespace": ns} {
		var out bytes.Buffer
		if err := repository.Fetch(ctx, get, read, &out, id); err != nil || !bytes.Equal(out.Bytes(), plain) {
			t.Fatalf("with the %s key: %v", name, err)
		}
	}
	first := srv.Object("repo", backups[0].Dir+"data/00000.age")
	if !bytes.HasPrefix(first.Body, []byte(repository.Header)) {
		t.Fatal("a part does not begin with an age header")
	}
	stranger, _ := age.GenerateX25519Identity()
	if err := repository.Fetch(ctx, get, read, &bytes.Buffer{}, stranger); err == nil {
		t.Fatal("another key decrypts")
	}
}

func TestABackupRoundTripsWithEitherKey(t *testing.T) {
	for _, size := range []int{0, 999, 1000, 2500} {
		roundTrip(t, size)
	}
}

func TestFetchRefusesAPartThatDoesNotMatchTheManifest(t *testing.T) {
	escrow, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{escrow.Recipient().String()})
	parts := map[string][]byte{}
	upload := func(_ context.Context, name string, body []byte) error { parts[name] = body; return nil }
	payload, err := repository.Write(context.Background(), strings.NewReader("dump"), recipients, upload, 1000, "x")
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Payload: payload}
	tampered := func(_ context.Context, name string) ([]byte, error) {
		b := bytes.Clone(parts[name])
		b[len(b)-1] ^= 1
		return b, nil
	}
	var out bytes.Buffer
	if err := repository.Fetch(context.Background(), tampered, m, &out, escrow); err == nil || out.Len() != 0 {
		t.Fatalf("a changed part: %v, %d bytes written", err, out.Len())
	}
	missing := func(context.Context, string) ([]byte, error) { return nil, errors.New("gone") }
	if err := repository.Fetch(context.Background(), missing, m, &out, escrow); err == nil {
		t.Fatal("a missing part")
	}
}

func TestWriteRefusesToStoreUnencrypted(t *testing.T) {
	if _, err := repository.Write(context.Background(), strings.NewReader("x"), nil, nil, 10, "x"); err == nil {
		t.Fatal("no recipient")
	}
}

func TestReadIdentitySkipsCommentsAndTakesLowerCase(t *testing.T) {
	id, _ := age.GenerateX25519Identity()
	got, err := repository.ReadIdentity("# created: today\n# public key: x\n" + strings.ToLower(id.String()) + "\n")
	if err != nil || got.String() != id.String() {
		t.Fatalf("%v", err)
	}
	if _, err := repository.ReadIdentity("# nothing\n"); err == nil {
		t.Fatal("no identity")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// A record's key names its data set, its type and its run; RecordKey writes it and ParseRecordKey reads it back, and keys
// of any other shape are no record.
func TestARecordKeyNamesItsDataSetTypeAndRun(t *testing.T) {
	d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "web-app-postgresql"}
	for _, kind := range []string{"drill", "restore"} {
		key, err := d.RecordKey(kind, "20261124t131100z")
		if err != nil {
			t.Fatal(err)
		}
		got, gotKind, run, ok := repository.ParseRecordKey(key)
		if !ok || got != d || gotKind != kind || run != "20261124t131100z" {
			t.Fatalf("%s: %v %s %s %v", key, got, gotKind, run, ok)
		}
	}
	for _, key := range []string{
		"steel/web-app/web-app-postgresql/records/other/2026/11/24/20261124t131100z.json",
		"steel/web-app/web-app-postgresql/records/drill/2026/11/25/20261124t131100z.json",
		"steel/web-app/web-app-postgresql/backups/2026/11/24/20261124t131100z/manifest.json",
		"steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t131100z.txt",
	} {
		if _, _, _, ok := repository.ParseRecordKey(key); ok {
			t.Errorf("%s is a record", key)
		}
	}
}
