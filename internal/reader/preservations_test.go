package reader_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

var (
	keepFrom  = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	keepUntil = keepFrom.AddDate(0, 0, 90)
	keepKeys  = []string{repository.PreservationRecordName, "web-app/x/backups/y/r/data/00000.age", "web-app/x/backups/y/r/manifest.json"}
)

type keeping struct {
	srv    *s3test.Server
	r      *reader.Reader
	reg    *metrics.Registry
	client *dynfake.FakeDynamicClient
	now    time.Time
}

func preservationObject(name, phase string) *unstructured.Unstructured {
	status := map[string]any{}
	if phase != "" {
		status["phase"] = phase
	}
	if phase == "Preserved" {
		status["bucket"], status["until"] = "region-b/b-keep", keepUntil.Format(time.RFC3339)
		status["objects"], status["bytes"] = int64(len(keepKeys)), int64(3*len(keepKeys))
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/" + api.Version, "kind": "Preservation",
		"metadata": map[string]any{"name": name, "namespace": "web-app", "uid": "uid-" + name, "creationTimestamp": keepFrom.Format(time.RFC3339)},
		"spec":     map[string]any{"dataSetRef": map[string]any{"name": "db"}, "class": "long"},
		"status":   status,
	}}
}

func keepKey(name, key string) string {
	return repository.PreservationPrefix("steel", "web-app", "uid-"+name) + key
}

// preserved is a reader of the two-site placement with the class long at region-b, whose bucket holds the complete copy
// of the Preserved preservation keep, beside the other preservations named by their phase.
func preserved(t *testing.T, objects ...kruntime.Object) *keeping {
	t.Helper()
	srv, r, reg := setup(t)
	srv.AddBucket("b-keep", "region-b", 90, map[string][]string{"reader": {s3test.Get, s3test.List}})
	spec := placementtest.Pair()
	spec.Sites["region-b"]["keep"] = placementtest.Store{Bucket: "b-keep", Days: 90}
	pair := spec.Plans["pair"]
	pair.Preservation = []placementtest.Preservation{{Name: "long", Site: "region-b", Class: "keep"}}
	spec.Plans["pair"] = pair
	r.Placement, r.Locations = placementtest.Read(t, spec), locations(t, srv, spec)
	k := &keeping{srv: srv, r: r, reg: reg, now: keepFrom.Add(time.Hour)}
	r.Now = func() time.Time { return k.now }
	r.Open = func(_ string, st placement.Store) (store.Store, error) {
		return srv.Client(st.Region, "reader").Bucket(st.Bucket), nil
	}
	for _, key := range keepKeys {
		srv.Store("b-keep", keepKey("keep", key), []byte("age"), keepFrom, &s3test.Object{LockMode: "COMPLIANCE", LockUntil: keepUntil})
	}
	k.client = dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(),
		map[schema.GroupVersionResource]string{api.Preservations: "PreservationList"}, append(objects, preservationObject("keep", "Preserved"))...)
	r.PreservationAPI = recorded.For("", "yoink-preservation-reader").Dynamic(k.client)
	return k
}

func (k *keeping) poll() string {
	k.r.Poll(context.Background())
	return series(k.reg)
}

const keepLabels = `{dataset="db",namespace="web-app",preservation="keep"} `

func has(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l+"\n") {
			t.Errorf("no %s:\n%s", l, preservationLines(out))
		}
	}
}

func preservationLines(out string) string {
	var kept []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "yoink_preservation") {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}

// A copy just Preserved is measured by the first poll that sees it, and nothing of it reaches the repositories' series.
func TestAPreservedCopyIsMeasuredApartFromTheRepositories(t *testing.T) {
	k := preserved(t)
	out := k.poll()
	has(t, out, "yoink_preservation_complete"+keepLabels+"1", "yoink_preservation_lock_wrong"+keepLabels+"0",
		"yoink_preservation_measured_timestamp_seconds"+keepLabels+itoa(k.now.Unix()),
		"yoink_preservations_listed_timestamp_seconds "+itoa(k.now.Unix()))
	others := func(out string) string {
		var lines []string
		for _, l := range strings.Split(out, "\n") {
			if l != "" && !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, "yoink_preservation") {
				lines = append(lines, l)
			}
		}
		return strings.Join(lines, "\n")
	}
	k.r.PreservationAPI = nil
	without := k.poll()
	if others(without) != others(out) {
		t.Errorf("a preserved copy changes other series:\n%s\n---\n%s", others(out), others(without))
	}
	if preservationLines(without) != "" {
		t.Errorf("series without preservations:\n%s", preservationLines(without))
	}
}

func TestACopyThatLacksAnObjectIsIncomplete(t *testing.T) {
	k := preserved(t)
	k.srv.Delete("b-keep", keepKey("keep", keepKeys[1]))
	has(t, k.poll(), "yoink_preservation_complete"+keepLabels+"0")
	// a bucket that lists nothing of an unexpired copy is measured, and incomplete
	for _, key := range keepKeys {
		k.srv.Delete("b-keep", keepKey("keep", key))
	}
	k.now = k.now.Add(time.Hour)
	has(t, k.poll(), "yoink_preservation_complete"+keepLabels+"0", "yoink_preservation_measured_timestamp_seconds"+keepLabels+itoa(k.now.Unix()))
}

// The promise is status.until: a lock that ends before it, or of another mode, is wrong; one longer or held is not.
func TestALockThatEndsBeforeThePromiseIsWrong(t *testing.T) {
	for name, c := range map[string]struct {
		lock s3test.Object
		want string
	}{
		"shorter":              {s3test.Object{LockMode: "COMPLIANCE", LockUntil: keepUntil.Add(-24 * time.Hour)}, "1"},
		"within the tolerance": {s3test.Object{LockMode: "COMPLIANCE", LockUntil: keepUntil.Add(-10 * time.Minute)}, "0"},
		"governance":           {s3test.Object{LockMode: "GOVERNANCE", LockUntil: keepUntil}, "1"},
		"longer":               {s3test.Object{LockMode: "COMPLIANCE", LockUntil: keepUntil.AddDate(1, 0, 0)}, "0"},
		"held":                 {s3test.Object{LockMode: "COMPLIANCE", LockUntil: keepUntil, LegalHold: "ON"}, "0"},
	} {
		t.Run(name, func(t *testing.T) {
			k := preserved(t)
			lock := c.lock
			k.srv.Store("b-keep", keepKey("keep", keepKeys[1]), []byte("age"), keepFrom.Add(time.Second), &lock)
			has(t, k.poll(), "yoink_preservation_lock_wrong"+keepLabels+c.want)
		})
	}
}

func TestAnExpiredCopyHasNoSeries(t *testing.T) {
	k := preserved(t)
	k.poll()
	k.now = keepUntil
	for _, key := range keepKeys {
		k.srv.Delete("b-keep", keepKey("keep", key))
	}
	if out := preservationLines(k.poll()); strings.Contains(out, `preservation="keep"`) {
		t.Errorf("series of an expired copy:\n%s", out)
	}
}

func TestAFailedAndAnUnfinishedPreservationHaveTheirSeries(t *testing.T) {
	k := preserved(t, preservationObject("no", "Refused"), preservationObject("half", "NotPreserved"),
		preservationObject("new", ""), preservationObject("busy", "Copying"))
	out := k.poll()
	since := itoa(keepFrom.Unix())
	has(t, out,
		`yoink_preservation_failed{dataset="db",namespace="web-app",phase="Refused",preservation="no"} 1`,
		`yoink_preservation_failed{dataset="db",namespace="web-app",phase="NotPreserved",preservation="half"} 1`,
		`yoink_preservation_copying_since_timestamp_seconds{dataset="db",namespace="web-app",preservation="new"} `+since,
		`yoink_preservation_copying_since_timestamp_seconds{dataset="db",namespace="web-app",preservation="busy"} `+since)
}

// A failed list of the Preservations is no finding that there are none: what was last measured stays, and ages.
func TestAFailedListOfPreservationsKeepsTheSeriesAndTheirAge(t *testing.T) {
	k := preserved(t, preservationObject("no", "Refused"))
	first := preservationLines(k.poll())
	k.client.PrependReactor("list", "preservations", func(clienttesting.Action) (bool, kruntime.Object, error) {
		return true, nil, errors.New("the API server is away")
	})
	k.now = k.now.Add(4 * time.Hour)
	if got := preservationLines(k.poll()); got != first {
		t.Errorf("after a failed list:\n%s\nwant\n%s", got, first)
	}
}

// Without the rights on its bucket a copy is not measured: its measurement ages from when the reader first saw it, and
// nothing calls a lock wrong that was not read.
func TestACopyTheReaderMayNotReadIsNotMeasured(t *testing.T) {
	for name, rights := range map[string][]string{"no list": nil, "no get": {s3test.List}} {
		t.Run(name, func(t *testing.T) {
			k := preserved(t)
			k.srv.Buckets["b-keep"].Policy = map[string][]string{"reader": rights}
			first := k.now
			k.poll()
			k.now = k.now.Add(4 * time.Hour)
			out := k.poll()
			has(t, out, "yoink_preservation_measured_timestamp_seconds"+keepLabels+itoa(first.Unix()))
			if strings.Contains(out, "yoink_preservation_lock_wrong"+keepLabels+"1") || strings.Contains(out, "yoink_preservation_lock_wrong"+keepLabels+"3") ||
				strings.Contains(out, "yoink_preservation_complete"+keepLabels+"0") {
				t.Errorf("a finding of what was not read:\n%s", preservationLines(out))
			}
		})
	}
	// a key that may read objects but not their retention gets no lock at all
	t.Run("no retention", func(t *testing.T) {
		k := preserved(t)
		for _, key := range keepKeys {
			k.srv.Object("b-keep", keepKey("keep", key)).LockMode = ""
		}
		first := k.now
		k.poll()
		k.now = k.now.Add(4 * time.Hour)
		out := k.poll()
		has(t, out, "yoink_preservation_measured_timestamp_seconds"+keepLabels+itoa(first.Unix()), "yoink_preservation_lock_wrong"+keepLabels+"0")
	})
}

func TestWithoutAClassTheReaderListsNoPreservation(t *testing.T) {
	k := preserved(t)
	lists := 0
	k.client.PrependReactor("list", "preservations", func(clienttesting.Action) (bool, kruntime.Object, error) {
		lists++
		return false, nil, nil
	})
	k.r.Placement = placementtest.Read(t, placementtest.Pair())
	if out := preservationLines(k.poll()); out != "" || lists != 0 {
		t.Errorf("%d lists, series:\n%s", lists, out)
	}
}
