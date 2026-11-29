package copier_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var lfs = repository.DataSet{Cluster: "steel", Namespace: "gitlab", Name: "lfs"}

// bucketRun writes a bucket data set's run as the worker does: each new object's part under objects/<id>/ of the
// objects repository, then the run's index part and its manifest in the backups' repository, which references ids.
func bucketRun(t *testing.T, srv *s3test.Server, run string, ids []string, fresh []string) {
	t.Helper()
	partCounts := make([]int, len(ids))
	for i := range partCounts {
		partCounts[i] = 1
	}
	writeBucketRun(t, srv, run, ids, fresh, partCounts)
}

func writeBucketRun(t *testing.T, srv *s3test.Server, run string, ids []string, fresh []string, partCounts []int) {
	t.Helper()
	escrow, _ := age.GenerateX25519Identity()
	recipients, _ := repository.ParseRecipients([]string{escrow.Recipient().String()})
	c := srv.Client("region-a", "writer")
	ctx := context.Background()
	for _, id := range fresh {
		key, _ := lfs.ObjectPartKey(repository.ObjectPartName(id, 0))
		body := []byte("age-encryption.org/v1 object " + id)
		if err := c.Put(ctx, "a-r60", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body), "If-None-Match": "*"}); err != nil {
			t.Fatal(err)
		}
	}
	upload := func(ctx context.Context, name string, body []byte) error {
		key, _ := lfs.ObjectKey(run, name)
		return c.Put(ctx, "a-r30", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body), "If-None-Match": "*"})
	}
	payload, err := repository.Write(ctx, bytes.NewReader([]byte(`{"objects":[]}`)), recipients, upload, 1000, "bucket-index")
	if err != nil {
		t.Fatal(err)
	}
	m := &repository.Manifest{Kind: "bucket", DataSet: lfs, Run: run, Tier: "T0", Recipients: []string{escrow.Recipient().String()},
		Payload: payload, References: ids, ReferencePartCounts: partCounts}
	m.Started, _ = repository.RunTime(run)
	if err := repository.Commit(ctx, m, upload); err != nil {
		t.Fatal(err)
	}
}

func manifestIn(srv *s3test.Server, bucket, run string) *s3test.Object {
	key, _ := lfs.ObjectKey(run, repository.ManifestName)
	return srv.Object(bucket, key)
}

// The copier copies the objects repository before the backups' and publishes a run's manifest in the second region only
// once every object it references is in the second region's objects repository. It changes no lock: each copy takes the
// objects repository's 60 days from the copier's own write, which is never earlier than the first region's write, and
// no key there has a retention right (the stand refuses lock headers and has no retention action for any key).
func TestTheCopierCopiesTheObjectsFirstAndChangesNoLock(t *testing.T) {
	srv := stand(t)
	now := time.Date(2026, 11, 25, 4, 0, 0, 0, time.UTC)
	srv.Now = func() time.Time { return now }
	a, b := repository.NewObjectID(), repository.NewObjectID()
	bucketRun(t, srv, "20261125t040000z", []string{a, b}, []string{a, b})
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil || res.Waiting != 0 || res.Failed != 0 {
		t.Fatalf("result %+v, %v", res, err)
	}
	if manifestIn(srv, "b-r30", "20261125t040000z") == nil {
		t.Fatal("the run's manifest was not published although its objects are there")
	}
	for _, id := range []string{a, b} {
		key, _ := lfs.ObjectPartKey(repository.ObjectPartName(id, 0))
		o := srv.Object("b-r60", key)
		if o == nil || o.LockMode != "COMPLIANCE" || !o.LockUntil.Equal(now.AddDate(0, 0, 60)) {
			t.Fatalf("object %s in the second region: %+v", id, o)
		}
		if srv.Object("b-r30", key) != nil {
			t.Fatalf("object %s was copied into the backups' repository", id)
		}
	}
	// a later run reuses a: only its index part and manifest are new, and nothing of a is written or locked again
	now = now.Add(4 * time.Hour)
	bucketRun(t, srv, "20261125t080000z", []string{a}, nil)
	puts := srv.Methods[http.MethodPut]
	if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := srv.Methods[http.MethodPut] - puts; got != 2 {
		t.Errorf("%d PUTs, want the run's index part and its manifest", got)
	}
}

// A run's manifest waits while an object it references is not yet in the second region's objects repository, here
// because its copy failed; the objects repository's own pass still copies what it can.
func TestARunsManifestWaitsForItsObjectsInTheRemoteObjectsRepository(t *testing.T) {
	srv := stand(t)
	a, b := repository.NewObjectID(), repository.NewObjectID()
	bucketRun(t, srv, "20261125t040000z", []string{a, b}, []string{a, b})
	key, _ := lfs.ObjectPartKey(repository.ObjectPartName(a, 0))
	srv.Refuse = func(method, bucket, k string) bool {
		return method == http.MethodGet && bucket == "a-r60" && k == key
	}
	res, _ := newCopier(t, srv).Once(context.Background())
	other, _ := lfs.ObjectPartKey(repository.ObjectPartName(b, 0))
	if res.Waiting != 1 || res.Failed != 1 || srv.Object("b-r60", key) != nil || srv.Object("b-r60", other) == nil ||
		manifestIn(srv, "b-r30", "20261125t040000z") != nil {
		t.Fatalf("result %+v", res)
	}
	srv.Refuse = nil
	if res, err := newCopier(t, srv).Once(context.Background()); err != nil || res.Waiting != 0 || manifestIn(srv, "b-r30", "20261125t040000z") == nil {
		t.Fatalf("after recovery: %+v %v", res, err)
	}
}

// An object that lies in the backups' repository instead of the objects repository does not count for a manifest.
func TestAnObjectInTheBackupsRepositoryDoesNotCount(t *testing.T) {
	srv := stand(t)
	id := repository.NewObjectID()
	bucketRun(t, srv, "20261125t040000z", []string{id}, nil)
	key, _ := lfs.ObjectPartKey(repository.ObjectPartName(id, 0))
	body := []byte("age-encryption.org/v1 object")
	if err := srv.Client("region-a", "writer").Put(t.Context(), "a-r30", key, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)}); err != nil {
		t.Fatal(err)
	}
	res, _ := newCopier(t, srv).Once(t.Context())
	if res.Waiting != 1 || manifestIn(srv, "b-r30", "20261125t040000z") != nil {
		t.Fatalf("published with its object outside the objects repository: %+v", res)
	}
}

// When the objects repository's second region cannot be listed, no manifest that references objects is published.
func TestAnUnlistedRemoteObjectsRepositoryHoldsBackReferencingManifests(t *testing.T) {
	srv := stand(t)
	id := repository.NewObjectID()
	bucketRun(t, srv, "20261125t040000z", []string{id}, []string{id})
	backup(t, srv, "20261125t040000z", true)
	srv.Refuse = func(method, bucket, k string) bool { return bucket == "b-r60" && k == "" }
	res, err := newCopier(t, srv).Once(t.Context())
	plain, _ := ds.ObjectKey("20261125t040000z", repository.ManifestName)
	if err == nil || manifestIn(srv, "b-r30", "20261125t040000z") != nil || srv.Object("b-r30", plain) == nil {
		t.Fatalf("result %+v, %v", res, err)
	}
}

func TestAnEarlierWaitingRunDoesNotHoldBackALaterOne(t *testing.T) {
	srv := stand(t)
	shared, missing := repository.NewObjectID(), repository.NewObjectID()
	bucketRun(t, srv, "20261125t040000z", []string{shared, missing}, []string{shared, missing})
	bucketRun(t, srv, "20261125t080000z", []string{shared}, nil)
	key, _ := lfs.ObjectPartKey(repository.ObjectPartName(missing, 0))
	srv.Refuse = func(method, bucket, k string) bool {
		return method == http.MethodGet && bucket == "a-r60" && k == key
	}
	res, _ := newCopier(t, srv).Once(context.Background())
	if res.Waiting != 1 || manifestIn(srv, "b-r30", "20261125t080000z") == nil {
		t.Fatalf("earlier run should wait and later run should complete: %+v", res)
	}
}

func TestAbsentReferencedObjectKeepsReplicaManifestPending(t *testing.T) {
	srv := stand(t)
	id := repository.NewObjectID()
	const run = "20261125t040000z"
	bucketRun(t, srv, run, []string{id}, nil)
	result, err := newCopier(t, srv).Once(t.Context())
	if err != nil || result.Waiting != 1 || manifestIn(srv, "b-r30", run) != nil {
		t.Fatalf("missing referenced bytes: result=%+v error=%v", result, err)
	}
}

func TestReplicaUsesSealedCountWhenTheTrailingPartIsMissing(t *testing.T) {
	srv := stand(t)
	id := repository.NewObjectID()
	const run = "20261125t040000z"
	bucketRun(t, srv, run, []string{id}, []string{id})
	obj := manifestIn(srv, "a-r30", run)
	var manifest map[string]any
	if err := json.Unmarshal(obj.Body, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["referencePartCounts"] = []int{2}
	obj.Body, _ = json.Marshal(manifest)
	cp := newCopier(t, srv)
	result, err := cp.Once(t.Context())
	if err != nil || result.Waiting != 1 || manifestIn(srv, "b-r30", run) != nil {
		t.Fatalf("copied incomplete set: %+v %v", result, err)
	}
	// A surviving remote part may close the set even when the source has lost its copy.
	extra, _ := lfs.ObjectPartKey(repository.ObjectPartName(id, 1))
	body := []byte("retained ciphertext")
	if err := srv.Client("region-b", "copier").Put(t.Context(), "b-r60", extra, body, map[string]string{s3.HeaderChecksum: store.Checksum(body)}); err != nil {
		t.Fatal(err)
	}
	result, err = cp.Once(t.Context())
	if err != nil || result.Waiting != 0 || manifestIn(srv, "b-r30", run) == nil {
		t.Fatalf("failed to publish after recovery: %+v %v", result, err)
	}
}

func TestLegacyBucketReferenceWaitsForIndependentPartCount(t *testing.T) {
	srv := stand(t)
	id := repository.NewObjectID()
	const run = "20261125t040000z"
	writeBucketRun(t, srv, run, []string{id}, []string{id}, nil)
	cp := newCopier(t, srv)
	res, err := cp.Once(t.Context())
	if err != nil || res.Waiting != 1 || manifestIn(srv, "b-r30", run) != nil {
		t.Fatalf("unverified legacy point published: %+v %v", res, err)
	}
	bucketRun(t, srv, "20261126t040000z", []string{id}, nil)
	res, err = cp.Once(t.Context())
	if err != nil || res.Waiting != 0 || manifestIn(srv, "b-r30", run) == nil {
		t.Fatalf("verified legacy point unavailable: %+v %v", res, err)
	}
}

func TestConflictingCountFailsOnlyTheLegacyManifestUsingThatID(t *testing.T) {
	srv := stand(t)
	id, other := repository.NewObjectID(), repository.NewObjectID()
	writeBucketRun(t, srv, "20261123t040000z", []string{id}, nil, nil)
	writeBucketRun(t, srv, "20261123t080000z", []string{other}, nil, nil)
	writeBucketRun(t, srv, "20261124t040000z", []string{id, other}, []string{id, other}, []int{1, 1})
	writeBucketRun(t, srv, "20261125t040000z", []string{id}, nil, []int{2})
	res, err := newCopier(t, srv).Once(t.Context())
	if err == nil || res.Failed != 1 || res.Waiting != 1 || manifestIn(srv, "b-r30", "20261123t040000z") != nil || manifestIn(srv, "b-r30", "20261123t080000z") == nil {
		t.Fatalf("unreported or misattributed dispute: %+v %v", res, err)
	}
}

// A manifest's copy in the second region is locked for its class's days from the copier's write, an object's from its
// own: a manifest whose referenced object would be unlocked there before the manifest is held back, here because the
// copier copied the manifest of a run that reuses a long-copied object late. A later run stores the object again.
func TestAManifestWaitsWhileAReferencedObjectWouldBeUnlockedBeforeIt(t *testing.T) {
	srv := stand(t)
	now := time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC)
	srv.Now = func() time.Time { return now }
	a := repository.NewObjectID()
	bucketRun(t, srv, "20261101t040000z", []string{a}, []string{a})
	if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 29 days later a run reuses a; its manifest is copied 2 days late, when a's copy there ends its lock in 29 days
	now = now.AddDate(0, 0, 29)
	bucketRun(t, srv, "20261130t040000z", []string{a}, nil)
	now = now.AddDate(0, 0, 2)
	res, err := newCopier(t, srv).Once(context.Background())
	if err != nil || res.Waiting != 1 || manifestIn(srv, "b-r30", "20261130t040000z") != nil {
		t.Fatalf("published a manifest that outlives its object: %+v %v", res, err)
	}
}
