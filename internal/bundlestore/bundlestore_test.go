package bundlestore_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/bundlestore"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/gcs/gcstest"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle/bundletest"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type stand struct {
	srv    *s3test.Server
	stores []bundlestore.Store
	now    time.Time
}

// setup is two regions' bundle buckets, each locking every write for 730 days; the writer may put, get and list but
// not delete, and the reader only get and list.
func setup(t *testing.T) *stand {
	t.Helper()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv := s3test.New(map[string]string{"writer": "w", "reader": "r"})
	t.Cleanup(srv.Close)
	srv.Now = func() time.Time { return now }
	s := &stand{srv: srv, now: now}
	for region, bucket := range map[string]string{"region-a": "bundles-a", "region-b": "bundles-b"} {
		srv.AddBucket(bucket, region, 730, map[string][]string{
			"writer": {s3test.Put, s3test.Get, s3test.List},
			"reader": {s3test.Get, s3test.List},
		})
		s.stores = append(s.stores, bundlestore.Bucket{Store: srv.Client(region, "writer").Bucket(bucket), Name: region + "/" + bucket})
	}
	return s
}

// assemble builds a bundle of the images (layer contents) and a binary in a new directory.
func assemble(t *testing.T, created time.Time, layers ...string) (string, runtimebundle.Bundle) {
	t.Helper()
	dir := t.TempDir()
	b := runtimebundle.Bundle{Version: 1, Cluster: "staging", Created: created}
	for _, layer := range layers {
		layout, digest := bundletest.Image(t, layer)
		image, err := runtimebundle.AddImage(t.Context(), dir, layout, digest, "linux/amd64", "registry.example/library/tool")
		if err != nil {
			t.Fatal(err)
		}
		b.Images = append(b.Images, image)
	}
	var err error
	if b.Binary, err = runtimebundle.AddBinary(dir, bundletest.Binary(t, "the program"), "linux/amd64"); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimebundle.Write(dir, b); err != nil {
		t.Fatal(err)
	}
	return dir, b
}

func TestAPublishedBundleIsFetchedAndVerifiedFromEitherRegion(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "layer a", "layer b")
	var log bytes.Buffer
	prefix, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, s.now, 365*24*time.Hour, &log)
	if err != nil {
		t.Fatal(err)
	}
	if prefix != "bundles/staging/20261130T120000Z/" || !strings.Contains(log.String(), "7 blobs written") {
		t.Fatalf("prefix %s, log %s", prefix, &log)
	}
	// every write carries the bucket's lock
	for _, key := range s.srv.Keys("bundles-b") {
		if o := s.srv.Object("bundles-b", key); o.LockMode != "COMPLIANCE" || !o.LockUntil.After(s.now.AddDate(1, 11, 0)) {
			t.Fatalf("%s locked %s until %s", key, o.LockMode, o.LockUntil)
		}
	}
	reader := bundlestore.Bucket{Store: s.srv.Client("region-b", "reader").Bucket("bundles-b"), Name: "region-b/bundles-b"}
	newest, err := bundlestore.Newest(t.Context(), reader, "staging")
	if err != nil || newest != prefix {
		t.Fatalf("Newest = %s, %v", newest, err)
	}
	raw, _ := runtimebundle.Write(t.TempDir(), b) // the digest a person recorded: the same bundle.json
	got, digest, err := bundlestore.Fetch(t.Context(), reader, newest, t.TempDir(), raw)
	if err != nil || digest != raw || len(got.Images) != 2 {
		t.Fatalf("Fetch = %+v, %s, %v", got, digest, err)
	}
}

func TestNewestFindsOnlyCompletedTimestampedBundles(t *testing.T) {
	s := setup(t)
	reader := bundlestore.Bucket{Store: s.srv.Client("region-a", "reader").Bucket("bundles-a"), Name: "region-a/bundles-a"}
	put := func(key string) { s.srv.Store("bundles-a", "bundles/staging/"+key, nil, s.now, nil) }
	put("20261201T120000Z/index.json")
	put("20261131T120000Z/bundle.json")
	put("notes/bundle.json")
	put("20261201T120000Z/old/bundle.json")
	if got, err := bundlestore.Newest(t.Context(), reader, "staging"); err == nil || got != "" {
		t.Fatalf("no completed bundle: got %q, err=%v", got, err)
	}
	put("20261130T120000Z/bundle.json")
	put("20261129T120000Z/bundle.json")
	got, err := bundlestore.Newest(t.Context(), reader, "staging")
	if err != nil || got != bundlestore.Prefix("staging", s.now) {
		t.Fatalf("newest completed bundle: got %q, err=%v", got, err)
	}
}

func TestASecondRunWritesOnlyWhatChangedAndRelocksWhatIsAboutToBeUnlocked(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "layer a")
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, s.now, 365*24*time.Hour, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	fresh, err := bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "", s.now, 365*24*time.Hour)
	if err != nil || fresh == nil {
		t.Fatalf("FreshImage after publish = %v, %v", fresh, err)
	}
	// an hour later nothing changed: nothing goes up, and the newest bundle stays the one
	later := s.now.Add(time.Hour)
	var log bytes.Buffer
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, nil, s.stores, later, 365*24*time.Hour, &log); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "bundle bundles/staging/20261130T120000Z/ unchanged, 0 blobs written, 1 already held") {
		t.Fatalf("log %s", &log)
	}
	// 400 days on, the image's lock ends within the relock window: it is no longer fresh, and its blobs go up again
	far := s.now.AddDate(0, 0, 400)
	if fresh, _ := bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "", far, 365*24*time.Hour); fresh != nil {
		t.Fatal("an image locked for less than the relock window counted as fresh")
	}
	s.srv.Now = func() time.Time { return far }
	log.Reset()
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, far, 365*24*time.Hour, &log); err != nil {
		t.Fatal(err)
	}
	// the bundle's own files are relocked as a new bundle too
	if !strings.Contains(log.String(), "written, 4 blobs written, 0 already held") {
		t.Fatalf("log %s", &log)
	}
}

func TestPublishChecksSharedBlobsOncePerStore(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "shared")
	layout, digest := bundletest.ImageWithoutMediaType(t, "shared")
	image, err := runtimebundle.AddImage(t.Context(), dir, layout, digest, "linux/amd64", "")
	if err != nil {
		t.Fatal(err)
	}
	b.Images = append(b.Images, image)
	if _, err := runtimebundle.Write(dir, b); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, s.now, time.Hour, &log); err != nil {
		t.Fatal(err)
	}
	// The binary, two manifests, one shared layer and one shared config.
	if got, want := s.srv.Count(http.MethodHead), 5*len(s.stores); got != want {
		t.Errorf("HEAD requests = %d, want %d", got, want)
	}
	if strings.Count(log.String(), "5 blobs written, 0 already held") != len(s.stores) {
		t.Errorf("unexpected publication counts: %s", &log)
	}
}

func TestFreshImageChecksSharedBlobsInEveryStore(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "shared layer")
	blobs, err := runtimebundle.ImageBlobs(t.Context(), dir, b.Images[0].Digest, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	// A layer uploaded with an earlier bundle at one site can expire long before a newer manifest.
	layer := blobs[1]
	key := bundlestore.BlobKey(layer.Digest)
	s.srv.Store("bundles-b", key, []byte("shared layer"), s.now.AddDate(-1, 0, 0), &s3test.Object{LockMode: "COMPLIANCE", LockUntil: s.now.Add(48 * time.Hour)})
	publish := func(now time.Time) {
		t.Helper()
		if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, now, 24*time.Hour, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
	}
	publish(s.now)
	later := s.now.Add(36 * time.Hour)
	fresh, err := bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "", later, 24*time.Hour)
	if err != nil || fresh != nil {
		t.Fatalf("shared layer nearing expiry: entry=%v, err=%v", fresh, err)
	}
	s.srv.Now = func() time.Time { return later }
	publish(later)
	fresh, err = bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "", later, 24*time.Hour)
	if err != nil || fresh == nil {
		t.Fatalf("relocked layer: entry=%v, err=%v", fresh, err)
	}
	s.srv.Delete("bundles-a", bundlestore.BlobKey(blobs[0].Digest))
	fresh, err = bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "", time.Time{}, 0)
	if err != nil || fresh != nil {
		t.Fatalf("config missing from one site: entry=%v, err=%v", fresh, err)
	}
}

func TestAStoredImageIsNamedFromItsManifestWithoutPullingIt(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "layer a")
	if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, s.now, time.Hour, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	got, err := bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/amd64", "registry.example/library/tool", s.now, time.Hour)
	if err != nil || got == nil || *got != b.Images[0] {
		t.Fatalf("FreshImage = %+v, %v; want %+v", got, err, b.Images[0])
	}
	got, err = bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/arm64", "registry.example/library/tool", s.now, time.Hour)
	if err != nil || got != nil {
		t.Fatalf("reused an amd64 image for arm64: %+v, %v", got, err)
	}
	blobs, err := runtimebundle.ImageBlobs(t.Context(), dir, b.Images[0].Digest, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	// A replacement config must not be able to change the platform claimed by this manifest.
	first := s.stores[0].(bundlestore.Bucket).Store.(*s3.Bucket)
	s.srv.Store(first.Name, bundlestore.BlobKey(blobs[0].Digest), []byte(`{"os":"linux","architecture":"arm64"}`), s.now, nil)
	got, err = bundlestore.FreshImage(t.Context(), s.stores, b.Images[0].Digest, "linux/arm64", "", s.now, time.Hour)
	if err == nil || got != nil {
		t.Fatalf("changed config: entry=%+v, err=%v", got, err)
	}
}

func TestAFetchRefusesAnotherRecordAndAPrefixOutsideTheBundles(t *testing.T) {
	s := setup(t)
	dir, b := assemble(t, s.now, "layer a")
	prefix, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, s.stores, s.now, time.Hour, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bundlestore.Fetch(t.Context(), s.stores[0], prefix, t.TempDir(), "sha256:"+strings.Repeat("0", 64)); err == nil {
		t.Fatal("a bundle that differs from the record was fetched")
	}
	if _, _, err := bundlestore.Fetch(t.Context(), s.stores[0], "blobs/", t.TempDir(), ""); err == nil {
		t.Fatal("a prefix outside bundles/ was fetched")
	}
}

// A bundle store on Google Cloud Storage locks each write for the store's days. Its object retention refuses to replace
// an object before its lock ends, so the store keeps a blob while its lock runs, whatever the relock window, and writes
// it again once the lock has ended; the bundle fetches from it as from any store.
func TestABundleStoreOfGoogleCloudStorageWritesABlobAgainOnceItsLockEnds(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	srv := gcstest.New(map[string]string{"GOOG1BUNDLER": "bundler-secret"}, "bundles-c")
	t.Cleanup(srv.Close)
	srv.Now = clock
	bucket, err := gcs.New(gcs.Config{Endpoint: srv.URL, Bucket: "bundles-c", Days: 30, Now: clock,
		Key: store.Credentials{AccessKey: "GOOG1BUNDLER", SecretKey: "bundler-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	stores := []bundlestore.Store{bundlestore.Bucket{Store: bucket, Name: "region-c/bundles-c"}}
	dir, b := assemble(t, now, "layer a")
	relock := 60 * 24 * time.Hour // longer than the store's lock: an S3 store would write everything again each run
	publish := func(want string) {
		t.Helper()
		var log bytes.Buffer
		if _, _, err := bundlestore.Publish(t.Context(), dir, b, b.Images, stores, now, relock, &log); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(log.String(), want) {
			t.Fatalf("log %s, not %q", &log, want)
		}
	}
	publish("4 blobs written, 0 already held")
	key := bundlestore.BlobKey(b.Binary.Digest)
	if o := srv.Live("bundles-c", key); o == nil || o.LockMode != store.Compliance || o.LockUntil.Before(now.AddDate(0, 0, 30)) {
		t.Fatalf("the binary is locked %+v", o)
	}
	now = now.Add(time.Hour)
	publish("0 blobs written, 4 already held")
	if fresh, err := bundlestore.FreshImage(t.Context(), stores, b.Images[0].Digest, "linux/amd64", "", now, relock); err != nil || fresh == nil {
		t.Fatalf("an image whose lock still runs is pulled again: %v, %v", fresh, err)
	}
	now = now.AddDate(0, 0, 31)
	if fresh, _ := bundlestore.FreshImage(t.Context(), stores, b.Images[0].Digest, "linux/amd64", "", now, relock); fresh != nil {
		t.Fatal("an image whose lock ended counted as fresh")
	}
	publish("4 blobs written, 0 already held")
	if o := srv.Live("bundles-c", key); o == nil || o.LockUntil.Before(now.AddDate(0, 0, 30)) {
		t.Fatalf("the binary is locked %+v after its rewrite", o)
	}
	newest, err := bundlestore.Newest(t.Context(), stores[0], "staging")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bundlestore.Fetch(t.Context(), stores[0], newest, t.TempDir(), ""); err != nil {
		t.Fatal(err)
	}
}
