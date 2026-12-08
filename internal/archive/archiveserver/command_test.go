package archiveserver

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/archive/archivetest"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

// The log store's identity is derived from a seed, 64 random characters the hosting
// generates, so it is made and kept with no manual step: the same seed gives the same identity in every replica
// and after every restart, its line end left out, and a seed shorter than a restore master's is refused.
func TestTheIdentityComesFromItsSeed(t *testing.T) {
	dir := t.TempDir()
	seed := strings.Repeat("k7Qz", 16)
	write := func(name, text string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	a, err := readSeedIdentity(write("a", seed))
	if err != nil {
		t.Fatal(err)
	}
	b, err := readSeedIdentity(write("b", seed+"\n"))
	if err != nil || b.String() != a.String() {
		t.Fatalf("the same seed: %v", err)
	}
	if c, _ := readSeedIdentity(write("c", strings.Repeat("x", 64))); c == nil || c.String() == a.String() {
		t.Fatal("another seed gives another identity")
	}
	if _, err := readSeedIdentity(write("short", "too short")); err == nil {
		t.Fatal("a short seed")
	}
	var sealed bytes.Buffer
	w, _ := age.Encrypt(&sealed, a.Recipient())
	_, _ = w.Write([]byte("log"))
	_ = w.Close()
	if _, err := age.Decrypt(&sealed, b); err != nil {
		t.Fatalf("a replica decrypts what another wrote: %v", err)
	}
}

// The program refuses to start without its bucket, region, identity seed and the log bucket's key in --log-key-dir/<region>, its
// cluster, its points' repositories and the catalog identity's key, which must be another than the log bucket's, and
// never takes a key on its command line or from its environment.
func TestTheProgramNeedsItsStoreAndIdentity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "seed")
	if err := os.WriteFile(file, []byte(strings.Repeat("s", 64)), 0o600); err != nil {
		t.Fatal(err)
	}
	catalog := keyDir(t, "catalog-key", "site-a", "site-b")
	oneSite := keyDir(t, "catalog-key", "site-a")
	stores := []string{"--region-endpoint", "region-a=https://s3.region-a.example.com", "--region-endpoint", "region-b=https://s3.region-b.example.com"}
	logKey := keyDir(t, "log-key", "region-a")
	// clipped, so the cases' appends never share an array
	logs := slices.Clip(append([]string{"--bucket", "b", "--region", "region-a", "--identity-seed", file, "--log-key-dir", logKey}, stores...))
	sites := []string{"--site", "site-a=region-a", "--site", "site-b=region-b"}
	points := append([]string{"--cluster", "inner", "--points", "site-a=points-a", "--points", "site-b=points-b", "--catalog-key-dir", catalog}, sites...)
	if err := Run(context.Background(), []string{"--help"}, 0); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help: %v", err)
	}
	withLogKey := func(dir string, args ...string) []string {
		return append(append([]string{"--bucket", "b", "--region", "region-a", "--identity-seed", file, "--log-key-dir", dir}, stores...), args...)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{append([]string{"--region", "region-a", "--identity-seed", file, "--log-key-dir", logKey}, points...), "--bucket"},
		{append([]string{"--bucket", "b", "--identity-seed", file, "--log-key-dir", logKey}, points...), "--region"},
		{append([]string{"--bucket", "b", "--region", "region-a", "--log-key-dir", logKey}, points...), "--identity-seed"},
		{append(logs, "--points", "site-a=p", "--site", "site-a=region-a", "--catalog-key-dir", catalog), "--cluster"},
		{append(logs, "--cluster", "inner", "--catalog-key-dir", catalog), "--points"},
		{append(logs, "--cluster", "inner", "--points", "site-a"), "--points"},
		{append(logs, "--cluster", "inner", "--points", "site-a=a", "--points", "site-a=b", "--catalog-key-dir", catalog), "site-a"},
		{append(logs, "--cluster", "inner", "--points", "site-a=a", "--site", "site-a=region-a"), "--catalog-key-dir"},
		{append([]string{"--bucket", "b", "--region", "region-a", "--identity-seed", file, "--log-key-dir", logKey, "--region-endpoint", "region-a=https://s3.region-a.example.com"}, points...), "region-b"},
		{append(logs, "--cluster", "inner", "--points", "site-a=a", "--site", "site-a=region-a", "--catalog-key-dir", filepath.Join(dir, "none")), "catalog identity's key"},
		{append(append(logs, points...), "--catalog-key-dir", oneSite), "site site-b"},
		{append(append([]string{"--bucket", "b", "--region", "region-a", "--identity-seed", file}, stores...), points...), "--log-key-dir"},
		{withLogKey(filepath.Join(dir, "none"), points...), "the log bucket's key"},
		// the log key is the log bucket's region's, not another site's
		{withLogKey(keyDir(t, "log-key", "region-b"), points...), "the log bucket's key: the key of site region-a"},
		{withLogKey(keyDir(t, "catalog-key", "region-a"), points...), "another identity"},
		{append(logs, points...), "--tls-cert-file"},
	} {
		// a key in the environment is no key of the program's
		t.Setenv("AWS_ACCESS_KEY_ID", "env-key")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
		if err := Run(context.Background(), c.args, 0); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want an error naming %s", c.args, err, c.want)
		}
	}
}

// The log bucket's key and the catalog identity's are read from their files again at every use, so a key the
// ExternalSecret rotates reaches the running server with its next request, with no restart: the next request after
// a rewrite signs with the new key, and a key the store does not know fails it.
func TestTheKeysAreReadAtEveryUse(t *testing.T) {
	srv := s3test.New(map[string]string{"logs-1": "secret", "logs-2": "secret"})
	t.Cleanup(srv.Close)
	srv.AddBucket(archivetest.Bucket, "region-a", 0, map[string][]string{
		"logs-1": {s3test.Put, s3test.Get, s3test.List, s3test.Delete}, "logs-2": {s3test.Put, s3test.Get, s3test.List, s3test.Delete}})
	addresses, err := s3.ParseAddresses([]string{"region-a=" + srv.URL, "region-b=" + srv.URL}, true)
	if err != nil {
		t.Fatal(err)
	}
	// the log key lies in the log bucket's region's directory, region-a; the catalog reads each site with its site's key
	dir := keyDir(t, "logs-1", "region-a", "site-a", "site-b")
	rotate := func(site, access string) {
		if err := os.WriteFile(filepath.Join(dir, site, "access_key"), []byte(access+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id, _ := age.GenerateX25519Identity()
	store := logStore(keyStores(addresses, map[string]string{"region-a": "region-a"}, nil, dir), "region-a", archivetest.Bucket, id)
	ctx := context.Background()
	if err := store.Put(ctx, archivetest.StepLog("shop", "uid-1", "capture-1", "a", "first")); err != nil {
		t.Fatalf("with the first key: %v", err)
	}
	rotate("region-a", "unknown")
	if _, err := store.List(ctx, "shop"); err == nil {
		t.Fatal("a key the store does not know still reads the logs: the key was not read again")
	}
	rotate("region-a", "logs-2")
	if got, err := store.Get(ctx, "shop", archive.Name("uid-1", "capture-1", "a")); err != nil || got.Log != "first" {
		t.Fatalf("with the rotated key: %v", err)
	}
	// the catalog's keys lie by site, each site's repositories at its region
	catalog := keyStores(addresses, map[string]string{"site-b": "region-b", "site-a": "region-a"}, nil, dir)
	access := func(site string) (string, error) {
		st, err := catalog(site, "points")
		if err != nil {
			return "", err
		}
		return st.(*s3.Bucket).Client.Creds.AccessKey, nil
	}
	rotate("site-b", "catalog-1")
	if got, err := access("site-b"); err != nil || got != "catalog-1" {
		t.Fatalf("the catalog's store: %v %v", got, err)
	}
	rotate("site-b", "catalog-2")
	if got, err := access("site-b"); err != nil || got != "catalog-2" {
		t.Fatalf("the catalog's store after a rotation: %v %v", got, err)
	}
	rotate("site-a", "catalog-a")
	if got, err := access("site-a"); err != nil || got != "catalog-a" {
		t.Fatalf("each site's store signs with its own site's key: %v %v", got, err)
	}
	if err := os.Remove(filepath.Join(dir, "site-b", "secret_key")); err != nil {
		t.Fatal(err)
	}
	if _, err := access("site-b"); err == nil {
		t.Fatal("a key without its secret")
	}
}

// keyDir is a directory of an identity's keys as the hosting writes it: per site a directory with the files access_key
// and secret_key.
func keyDir(t *testing.T, access string, sites ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, site := range sites {
		if err := os.MkdirAll(filepath.Join(dir, site), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"access_key": access + "\n", "secret_key": "secret\n"} {
			if err := os.WriteFile(filepath.Join(dir, site, name), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return dir
}

// Whether a point's DataSet exists the server asks the cluster's API server with its own ServiceAccount: a DataSet that
// is not there exists not, and any other answer fails the request rather than say it is gone.
func TestTheServerAsksTheClusterWhetherADataSetExists(t *testing.T) {
	ds := &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": "DataSet",
		"metadata": map[string]any{"namespace": "shop", "name": "orders", "uid": "uid-1"}}}
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"}, ds)
	lookup := clusterDataSets{serverAPI.Dynamic(client)}
	if uid, ok, err := lookup.DataSet(context.Background(), "shop", "orders"); err != nil || !ok || uid != "uid-1" {
		t.Fatalf("an existing DataSet: %q %v %v", uid, ok, err)
	}
	if uid, ok, err := lookup.DataSet(context.Background(), "shop", "gone"); err != nil || ok || uid != "" {
		t.Fatalf("a DataSet that is gone: %q %v %v", uid, ok, err)
	}
	client.PrependReactor("get", "datasets", func(kt.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(api.DataSets.GroupResource(), "orders", nil)
	})
	if _, _, err := lookup.DataSet(context.Background(), "shop", "orders"); err == nil {
		t.Fatal("a refused get says nothing about the DataSet")
	}
}

// A site of --points that no --site names, as of a deployment that predates the flag, lies in the region named like it.
func TestASiteDefaultsToTheRegionOfItsName(t *testing.T) {
	repos := []archive.Repository{{Site: "region-a"}, {Site: "site-b"}}
	got, err := parseSites([]string{"site-b=region-b"}, repos)
	if err != nil || got["region-a"] != "region-a" || got["site-b"] != "region-b" {
		t.Fatalf("regions %v, %v", got, err)
	}
}

// A region of another driver than s3 is opened by its driver at the region's endpoint; an account key only for a
// region of such a driver.
func TestBackendsNameTheDriversOfRegions(t *testing.T) {
	addresses, err := s3.ParseAddresses([]string{"region-a=https://s3.region-a.example.com", "region-b=https://account-b.blob.example.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	regionOf := map[string]string{"site-a": "region-a", "site-b": "region-b"}
	got, err := parseBackends([]string{"site-a=s3", "site-b=azureBlob"}, []string{"site-b"}, addresses, regionOf)
	if err != nil {
		t.Fatal(err)
	}
	want := backend.Spec{Driver: "azureBlob", Endpoint: "https://account-b.blob.example.com", Region: "region-b", AccountKey: true}
	if len(got) != 1 || got["site-b"] != want {
		t.Fatalf("backends = %+v", got)
	}
	stores := keyStores(addresses, regionOf, got, keyDirOf(t, "site-b", map[string]string{"access_key": "account-b", "secret_key": "a2V5"}))
	st, err := stores("site-b", "points")
	if err != nil || st.Capabilities().Driver != "azureBlob" {
		t.Fatalf("site-b opens %v, %v", st, err)
	}
	for _, c := range []struct {
		drivers, accountKeys []string
	}{
		{[]string{"site-b=nfs"}, nil},
		{[]string{"site-c=azureBlob"}, nil},
		{[]string{"site-b=azureBlob", "site-b=azureBlob"}, nil},
		{nil, []string{"site-a"}},
	} {
		if _, err := parseBackends(c.drivers, c.accountKeys, addresses, regionOf); err == nil {
			t.Errorf("%v %v: accepted", c.drivers, c.accountKeys)
		}
	}
}

func keyDirOf(t *testing.T, site string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, site), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, site, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The log bucket may lie on any driver that removes objects: here on the Google Cloud Storage stand-in, by the log
// site's --driver, with that site's key.
func TestTheLogBucketLiesOnAnyDriver(t *testing.T) {
	srv := gcstest.New(map[string]string{"GOOG1LOGS": "logs-secret"}, archivetest.Bucket)
	t.Cleanup(srv.Close)
	addresses, err := s3.ParseAddresses([]string{"region-c=" + srv.URL}, false)
	if err != nil {
		t.Fatal(err)
	}
	regionOf := map[string]string{"site-c": "region-c"}
	backends, err := parseBackends([]string{"site-c=gcs"}, nil, addresses, regionOf)
	if err != nil {
		t.Fatal(err)
	}
	dir := keyDirOf(t, "site-c", map[string]string{"access_key": "GOOG1LOGS", "secret_key": "logs-secret"})
	id, _ := age.GenerateX25519Identity()
	logs := logStore(keyStores(addresses, regionOf, backends, dir), "site-c", archivetest.Bucket, id)
	ctx := context.Background()
	log := archivetest.StepLog("shop", "uid-1", "capture-1", "a", "kept on gcs")
	if err := logs.Put(ctx, log); err != nil {
		t.Fatal(err)
	}
	if got, err := logs.Get(ctx, "shop", log.Name); err != nil || got.Log != "kept on gcs" {
		t.Fatalf("Get = %v, %v", got, err)
	}
	if err := logs.Delete(ctx, "shop", log.Name); err != nil {
		t.Fatal(err)
	}
	if listed, err := logs.List(ctx, "shop"); err != nil || len(listed) != 0 {
		t.Fatalf("after its removal: %v, %v", listed, err)
	}
}
