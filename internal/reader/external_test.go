package reader_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

// readerAPI records the requests the age reader makes for the External DataSets it observes itself, which its account
// makes with the role yoink-reader.
var readerAPI = recorded.For("", "yoink-reader")

// TestMain fails the package on a recorded request yoink-reader lacks.
func TestMain(m *testing.M) {
	recorded.Main(m)
}

// observed is a reader of the two-site placement that also observes one External data set: the objects under a
// prefix of the bucket events at region-a, which no plan names, expected every 30 minutes. Its clock stands at noon.
func observed(t *testing.T, prefix string) (*s3test.Server, *reader.Reader, *metrics.Registry, time.Time) {
	t.Helper()
	srv, r, reg := setup(t)
	srv.AddBucket("events", "region-a", 0, map[string][]string{"reader": {s3test.List}})
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	srv.Now = func() time.Time { return now }
	r.Now = func() time.Time { return now }
	r.Sources = []reader.Source{{DataSet: "logs/archive-ingest", Site: "region-a", Prefix: prefix, Every: 30 * time.Minute,
		Bucket: backend.Spec{Driver: "s3", Region: "region-a", Bucket: "events"}}}
	r.Open = func(site string, st placement.Store) (store.Store, error) {
		if site != "region-a" {
			return nil, errors.New("no key of site " + site)
		}
		return srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
	}
	return srv, r, reg, now
}

const (
	observedNewest   = `yoink_newest_timestamp_seconds{dataset="logs/archive-ingest",location="region-a"} `
	observedInterval = `yoink_interval_seconds{dataset="logs/archive-ingest",location="region-a"} 1800`
)

// An observed data set's age is its newest object's under the prefix of the day, served as a Sealed data set's is, so
// the same alert judges both. It is someone else's point: no plan counts it as a copy.
func TestAnObservedDataSetsNewestObjectUnderItsPrefixIsItsAge(t *testing.T) {
	srv, r, reg, now := observed(t, "events/cluster=a/%Y/%m/%d/")
	r.Placement = placementtest.Read(t, placementtest.Pair())
	srv.Store("events", "events/cluster=a/2026/12/01/0900.json", []byte("x"), now.Add(-3*time.Hour), nil)
	srv.Store("events", "events/cluster=a/2026/12/01/1130.json", []byte("x"), now.Add(-30*time.Minute), nil)
	srv.Store("events", "events/cluster=b/2026/12/01/1159.json", []byte("x"), now.Add(-time.Minute), nil) // another prefix
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{observedNewest + itoa(now.Add(-30*time.Minute).Unix()), observedInterval} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "logs/archive-ingest") && !strings.HasPrefix(line, "yoink_newest_timestamp_seconds") && !strings.HasPrefix(line, "yoink_interval_seconds") {
			t.Fatalf("an observed data set has a series beside its age and interval: %s", line)
		}
	}
	f := r.Findings()
	got := f.External["logs/archive-ingest"]
	want := api.ExternalFinding{Location: "region-a", Newest: now.Add(-30 * time.Minute), Listed: now}
	if got != want {
		t.Fatalf("the finding %+v, want %+v", got, want)
	}
	if _, sealed := f.DataSets["logs/archive-ingest"]; sealed {
		t.Fatalf("an observed data set is among the repositories' findings: %+v", f.DataSets)
	}
}

// Shortly after midnight the day's prefix holds nothing yet: the reader then reads the day before, and likewise the
// hour before for a prefix by the hour, so that the age never jumps to unknown at a period's start.
func TestAnEmptyPrefixFallsBackToThePeriodBefore(t *testing.T) {
	for name, c := range map[string]struct{ prefix, key string }{
		"the day before":   {"events/%Y/%m/%d/", "events/2026/11/30/2350.json"},
		"the hour before":  {"events/%Y/%m/%d/%H/", "events/2026/12/01/11/50.json"},
		"the month before": {"events/%Y-%m/", "events/2026-11/x.json"},
		"the year before":  {"events/100%%/%Y/", "events/100%/2025/x.json"},
	} {
		t.Run(name, func(t *testing.T) {
			srv, r, reg, now := observed(t, c.prefix)
			written := now.Add(-13 * time.Hour)
			srv.Store("events", c.key, []byte("x"), written, nil)
			r.Poll(context.Background())
			if out := series(reg); !strings.Contains(out, observedNewest+itoa(written.Unix())) {
				t.Fatalf("no age from the period before:\n%s", out)
			}
		})
	}
}

// A prefix without a time has no period before, and a data set that never had an object has an interval and no age:
// the alert on a data set without any point then sees it.
func TestAnObservedDataSetWithoutAnObjectHasAnIntervalAndNoAge(t *testing.T) {
	_, r, reg, now := observed(t, "events/")
	r.Poll(context.Background())
	out := series(reg)
	if !strings.Contains(out, observedInterval) || strings.Contains(out, observedNewest) {
		t.Fatalf("an empty prefix:\n%s", out)
	}
	if got := r.Findings().External["logs/archive-ingest"]; got != (api.ExternalFinding{Location: "region-a", Listed: now}) {
		t.Fatalf("the finding %+v", got)
	}
}

// A listing that fails is no finding of an empty prefix: the age stays what the last listing showed, and the finding
// says why the listing failed and when the last one succeeded.
func TestAFailedListingOfAnObservedPrefixKeepsItsAge(t *testing.T) {
	srv, r, reg, now := observed(t, "events/%Y/%m/%d/")
	srv.Store("events", "events/2026/12/01/1130.json", []byte("x"), now.Add(-30*time.Minute), nil)
	r.Poll(context.Background())
	srv.Buckets["events"].Policy = map[string][]string{}
	later := now.Add(5 * time.Minute)
	r.Now = func() time.Time { return later }
	r.Poll(context.Background())
	if out := series(reg); !strings.Contains(out, observedNewest+itoa(now.Add(-30*time.Minute).Unix())) || !strings.Contains(out, observedInterval) {
		t.Fatalf("after a failed listing:\n%s", out)
	}
	got := r.Findings().External["logs/archive-ingest"]
	if got.Error == "" || !got.Listed.Equal(now) || !got.Newest.Equal(now.Add(-30*time.Minute)) {
		t.Fatalf("the finding after a failed listing: %+v", got)
	}
	// a site the reader holds no key of fails the same way, from the first poll on
	r.Sources[0].Site = "region-c"
	r.Poll(context.Background())
	if got := r.Findings().External["logs/archive-ingest"]; !strings.Contains(got.Error, "region-c") || got.Location != "region-c" {
		t.Fatalf("the finding without a key: %+v", got)
	}
}

// A data set that is no longer observed loses its series at the next poll.
func TestADataSetThatIsNoLongerObservedLosesItsSeries(t *testing.T) {
	srv, r, reg, now := observed(t, "events/%Y/%m/%d/")
	srv.Store("events", "events/2026/12/01/1130.json", []byte("x"), now.Add(-30*time.Minute), nil)
	r.Poll(context.Background())
	r.Sources = nil
	r.Poll(context.Background())
	if out := series(reg); strings.Contains(out, "logs/archive-ingest") {
		t.Fatalf("the series stayed:\n%s", out)
	}
	if f := r.Findings(); len(f.External) != 0 {
		t.Fatalf("the finding stayed: %+v", f.External)
	}
}

func dataSet(namespace, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": api.Group + "/" + api.Version, "kind": "DataSet",
		"metadata": map[string]any{"namespace": namespace, "name": name}, "spec": spec}}
}

// The reader finds what it observes in the cluster's DataSets: those with an objectPrefix source, and every data
// set's newest finished restores. A DataSet it cannot follow is named and does not hide the others.
func TestTheSourcesAreTheDataSetsWithAnObjectPrefix(t *testing.T) {
	source := func(every string) map[string]any {
		return map[string]any{"points": "External", "source": map[string]any{"objectPrefix": map[string]any{
			"siteRef": "region-a", "prefix": "events/%Y/%m/%d/", "expectedEvery": every,
			"backend": map[string]any{"driver": "s3", "endpoint": "https://s3.region-a.example.com", "region": "region-a", "bucket": "events", "addressing": "path"},
		}}}
	}
	// a data set whose points a procedure lists: the coordinator recorded the newest listing in its status
	listedSpec := map[string]any{"points": "External", "subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "orders"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "snapshots"}}
	snapshots := dataSet("shop", "orders-snapshots", listedSpec)
	snapshots.Object["status"] = map[string]any{"external": map[string]any{"lastListed": "2026-12-01T12:00:00Z", "newest": "2026-12-01T11:36:09Z",
		"resource": map[string]any{"id": "db-1", "location": "region-a"}, "schedule": map[string]any{"every": "1h", "retention": "14d"}}}
	unlisted := dataSet("shop", "carts-snapshots", listedSpec) // not listed yet
	// a data set whose restores ended: the coordinator keeps the newest in its status, oldest first
	restored := dataSet("shop", "carts", map[string]any{"subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "carts"},
		"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "database"}})
	restored.Object["status"] = map[string]any{"nextRestoreTest": map[string]any{"at": "2026-12-02T05:00:00Z", "tier": "t1", "every": "1d", "rule": int64(1), "select": "latest"}, "restores": []any{
		map[string]any{"restore": "carts-test-1", "mode": "drill", "tier": "t1", "phase": "Failed", "finished": "2026-11-30T05:00:40Z"},
		map[string]any{"restore": "carts-copy", "mode": "beside", "tier": "t1", "phase": "Succeeded", "finished": "2026-11-30T09:00:00Z", "seconds": int64(300), "dataAgeSeconds": int64(7200)},
		map[string]any{"restore": "carts-test-2", "mode": "drill", "tier": "t1", "phase": "Succeeded", "finished": "2026-12-01T05:01:00Z", "seconds": int64(60), "dataAgeSeconds": int64(3600)},
	}}
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"},
		dataSet("logs", "archive-ingest", source("30m")),
		dataSet("logs", "broken", source("soon")),
		dataSet("shop", "orders", map[string]any{"subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "orders"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "database"}}),
		snapshots, unlisted, restored,
	)
	observed, err := reader.Sources(context.Background(), readerAPI.Dynamic(client))
	got, listed, restores := observed.Sources, observed.Listed, observed.Restored
	if err == nil || !strings.Contains(err.Error(), "logs/broken") {
		t.Fatalf("the DataSet with a wrong interval is not named: %v", err)
	}
	want := reader.Source{DataSet: "logs/archive-ingest", Site: "region-a", Prefix: "events/%Y/%m/%d/", Every: 30 * time.Minute,
		Bucket: backend.Spec{Driver: "s3", Endpoint: "https://s3.region-a.example.com", Region: "region-a", Bucket: "events", PathStyle: true}}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("the sources %+v, want %+v", got, want)
	}
	wantListed := reader.Listed{DataSet: "shop/orders-snapshots", Location: "region-a", Newest: time.Date(2026, 12, 1, 11, 36, 9, 0, time.UTC), Every: time.Hour}
	if len(listed) != 1 || listed[0] != wantListed {
		t.Fatalf("the listed data sets %+v, want %+v", listed, wantListed)
	}
	// each data set's newest restore test and newest restore of a person, whatever lies between them
	if len(restores) != 2 || restores[0].DataSet != "shop/carts" || restores[0].Type != "drill" || !restores[0].Passed || restores[0].Tier != "t1" ||
		!restores[0].Finished.Equal(time.Date(2026, 12, 1, 5, 1, 0, 0, time.UTC)) || *restores[0].Seconds != 60 || *restores[0].DataAgeSeconds != 3600 ||
		restores[1].Type != "restore" || !restores[1].Passed || *restores[1].Seconds != 300 {
		t.Fatalf("the restores %+v", restores)
	}
	// and how often its restore test is due, by the tier rule the scheduler runs for it
	if want := (reader.RestoreTest{DataSet: "shop/carts", Tier: "t1", Every: 24 * time.Hour}); len(observed.RestoreTests) != 1 || observed.RestoreTests[0] != want {
		t.Fatalf("the restore tests %+v, want %+v", observed.RestoreTests, want)
	}
}

// A data set whose points a procedure lists has the same two series, from the newest listing: its dataset is
// <namespace>/<name> and its location where the points' maker says they lie, such as the provider's region, so the
// alert that judges every data set's age judges it by the labels it had.
func TestAListedDataSetsAgeCarriesItsMakersLocation(t *testing.T) {
	_, r, reg := setup(t)
	r.Placement = placementtest.Read(t, placementtest.Pair())
	newest := time.Date(2026, 12, 1, 11, 36, 9, 0, time.UTC)
	r.Listed = []reader.Listed{{DataSet: "gitlab/gitlab-snapshots", Location: "region-x", Newest: newest, Every: time.Hour},
		{DataSet: "shop/new-snapshots", Location: "external"}}
	r.Poll(context.Background())
	out := series(reg)
	for _, want := range []string{
		`yoink_newest_timestamp_seconds{dataset="gitlab/gitlab-snapshots",location="region-x"} ` + itoa(newest.Unix()),
		`yoink_interval_seconds{dataset="gitlab/gitlab-snapshots",location="region-x"} 3600`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %s:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "-snapshots") && !strings.HasPrefix(line, "yoink_newest_timestamp_seconds{dataset=\"gitlab/") && !strings.HasPrefix(line, "yoink_interval_seconds{dataset=\"gitlab/") {
			t.Fatalf("a listed data set has another series, or one without a listing has any: %s", line)
		}
	}
}

// A prefix that names a part of the time the reader does not know is refused, never listed as it stands.
func TestAPrefixWithAnUnknownPartIsNotListed(t *testing.T) {
	srv, r, _, _ := observed(t, "events/%j/")
	srv.Store("events", "events/%j/x.json", []byte("x"), time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC), nil)
	r.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	r.Poll(context.Background())
	if got := r.Findings().External["logs/archive-ingest"]; !strings.Contains(got.Error, "%j") || !got.Newest.IsZero() {
		t.Fatalf("the finding %+v", got)
	}
}

// A replacement check restores an older point with the procedure that replaces its frozen one, not the data set's
// newest point: its series carry type="replacement", and the type="drill" series stay the newest restore test's, so a
// replacement check that passes after a failed restore test never hides the failure.
func TestAReplacementCheckHasSeriesOfItsOwn(t *testing.T) {
	restores := func(entries ...map[string]any) []reader.Restored {
		t.Helper()
		ds := dataSet("shop", "carts", map[string]any{"subjectRef": map[string]any{"apiVersion": "example.com/v1", "kind": "Database", "name": "carts"},
			"procedureRef": map[string]any{"kind": "ClusterBackupProcedure", "name": "database"}})
		list := make([]any, len(entries))
		for i, e := range entries {
			list[i] = e
		}
		ds.Object["status"] = map[string]any{"restores": list}
		client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{api.DataSets: "DataSetList"}, ds)
		observed, err := reader.Sources(context.Background(), readerAPI.Dynamic(client))
		if err != nil {
			t.Fatal(err)
		}
		return observed.Restored
	}
	kinds := func(got []reader.Restored) string {
		var out []string
		for _, r := range got {
			out = append(out, fmt.Sprintf("%s=%v", r.Type, r.Passed))
		}
		return strings.Join(out, " ")
	}
	test := func(phase, finished string) map[string]any {
		return map[string]any{"restore": "carts-test", "mode": "drill", "tier": "t1", "phase": phase, "finished": finished}
	}
	check := func(phase, finished string) map[string]any {
		return map[string]any{"restore": "carts-replace-0a1b2c3d4e", "mode": "drill", "check": "replacement", "tier": "t1", "phase": phase, "finished": finished}
	}
	if got := kinds(restores(test("Failed", "2026-11-30T05:00:00Z"), check("Succeeded", "2026-11-30T06:00:00Z"))); got != "drill=false replacement=true" {
		t.Fatalf("a replacement check that passed after a failed restore test: %s", got)
	}
	if got := kinds(restores(check("Failed", "2026-11-30T05:00:00Z"), test("Succeeded", "2026-11-30T06:00:00Z"))); got != "drill=true replacement=false" {
		t.Fatalf("a restore test that passed after a failed replacement check: %s", got)
	}
}
