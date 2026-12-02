package copier_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
)

func manifestKey(run string) string {
	key, _ := ds.ObjectKey(run, repository.ManifestName)
	return key
}

// Every point goes to every copy of its plan, each copy from its first source that holds it, and the copier logs what
// it did per copy and site.
func TestAPointFansOutAlongItsPlan(t *testing.T) {
	srv := chainStand(t)
	backup(t, srv, "20261124t040000z", true)
	var log bytes.Buffer
	c := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain()))
	c.Log = slog.New(slog.NewTextHandler(&log, nil))
	res, err := c.Once(context.Background())
	if err != nil || res.Copied != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, bucket := range []string{"b-r30", "c-r30"} {
		if srv.Object(bucket, manifestKey("20261124t040000z")) == nil {
			t.Errorf("no copy in %s", bucket)
		}
	}
	for _, want := range []string{
		"msg=copy plan=chain copy=second site=region-b copied=1 present=0 waiting=0 failed=0",
		"msg=copy plan=chain copy=third site=region-c copied=1 present=0 waiting=0 failed=0",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("no %q in\n%s", want, log.String())
		}
	}
	again, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain())).Once(context.Background())
	if err != nil || again.Copied != 0 || again.Present != 2 {
		t.Fatalf("a second pass %+v %v", again, err)
	}
}

// A copy whose first source cannot be listed reads from the next; the copy that failed holds back only itself.
func TestACopyWhoseSourceIsDownReadsFromTheNext(t *testing.T) {
	srv := chainStand(t)
	backup(t, srv, "20261124t040000z", true)
	srv.Refuse = func(method, bucket, key string) bool { return bucket == "b-r30" }
	res, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain())).Once(context.Background())
	if err == nil || res.Failed != 1 || srv.Object("c-r30", manifestKey("20261124t040000z")) == nil {
		t.Fatalf("%+v %v", res, err)
	}
}

// A copy added to a plan gets every point its source still holds, the history included.
func TestANewCopyBackfillsEveryPointItsSourceHolds(t *testing.T) {
	srv := chainStand(t)
	backup(t, srv, "20261123t040000z", true)
	backup(t, srv, "20261124t040000z", true)
	if _, err := newCopier(t, srv).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if srv.Object("c-r30", manifestKey("20261123t040000z")) != nil {
		t.Fatal("a copy before its plan named it")
	}
	res, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain())).Once(context.Background())
	if err != nil || res.Copied != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, run := range []string{"20261123t040000z", "20261124t040000z"} {
		if srv.Object("c-r30", manifestKey(run)) == nil {
			t.Errorf("%s not backfilled", run)
		}
	}
}

// Two plans that share their capture store: each point goes only to its own tier's plan's copies.
func TestEachPointGoesOnlyToItsOwnPlansCopies(t *testing.T) {
	srv := chainStand(t)
	spec := chain()
	chainPlan := spec.Plans["chain"]
	chainPlan.Tiers = []string{"t1"}
	spec.Plans["chain"] = chainPlan
	spec.Plans["pair"] = placementtest.Plan{
		Copies: []placementtest.Copy{
			{Name: "primary", Site: "region-a", Class: "r30", From: []string{placement.Capture}},
			{Name: "remote", Site: "region-b", Class: "r30", From: []string{"primary"}},
		},
		Records: []placementtest.Record{{Site: "region-a", Class: "r730"}},
		Tiers:   []string{"t2"},
	}
	backup(t, srv, "20261124t040000z", true) // its manifest names T2
	res, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, spec)).Once(context.Background())
	if err != nil || res.Copied != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if srv.Object("b-r30", manifestKey("20261124t040000z")) == nil || srv.Object("c-r30", manifestKey("20261124t040000z")) != nil {
		t.Fatalf("b %v, c %v", srv.Keys("b-r30"), srv.Keys("c-r30"))
	}
}

// The restore tests' records at the capture site go to every record copy of the plans, at any number of sites.
func TestRecordsGoToEveryRecordCopy(t *testing.T) {
	srv := chainStand(t)
	srv.AddBucket("c-r730", "region-c", 730, map[string][]string{"copier": {s3test.Put, s3test.List}})
	spec := chain()
	spec.Sites["region-c"]["r730"] = placementtest.Store{Bucket: "c-r730", Days: 730}
	plan := spec.Plans["chain"]
	plan.Records = []placementtest.Record{{Site: "region-a", Class: "r730"}, {Site: "region-b", Class: "r730"}, {Site: "region-c", Class: "r730"}}
	spec.Plans["chain"] = plan
	record := "steel/web-app/web-app-postgresql/records/drill/2026/11/24/20261124t050000z.json" // a record an earlier version wrote
	srv.Store("a-r730", record, []byte(`{"result":"PASS"}`), srv.Now(), nil)
	if _, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, spec)).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []string{"b-r730", "c-r730"} {
		if srv.Object(bucket, record) == nil {
			t.Errorf("no record in %s", bucket)
		}
	}
}

func TestANewReplicaFallsBackWhenItsPreferredSourceManifestCannotBeRead(t *testing.T) {
	srv := chainStand(t)
	const run = "20261124t040000z"
	backup(t, srv, run, true)
	key := manifestKey(run)
	// The first leg can write the second site's copy, but its manifest cannot be read back there.
	srv.Refuse = func(method, bucket, k string) bool { return method == http.MethodGet && bucket == "b-r30" && k == key }
	res, err := copierOf(srv, config.Platform{Cluster: "steel"}, placementtest.Read(t, chain())).Once(t.Context())
	if err != nil || res.Failed != 0 || res.Copied != 2 {
		t.Fatalf("chain with unreadable intermediate manifest: %+v, %v", res, err)
	}
	if got := srv.Object("c-r30", key); got == nil || !bytes.Equal(got.Body, srv.Object("a-r30", key).Body) {
		t.Fatal("third site did not receive the primary site's manifest")
	}
}
