package coordinator

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func siteRule(every, site string, selects ...any) map[string]any {
	r := rule(every, selects...)
	r["siteRef"] = site
	return r
}

// A rule that names a site freezes it in its test's schedule and selects the point every other rule of its selection
// does, so that a site which lacks that point fails the test. A rule that names none makes the test it always made.
func TestARulesSiteIsFrozenInItsTest(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "latest"), siteRule("168h", "site-b", "latest", "random")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	for range 4 {
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{points: []string{pointID("1")}}}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		finishTests(t, platform)
	}
	tests := restoreTests(t, platform)
	for name, want := range map[string]struct{ point, site string }{
		"orders-test-latest-20261127t0000z":        {pointID("9"), ""},
		"orders-test-latest-site-b-20261123t0000z": {pointID("9"), "site-b"},
		"orders-test-random-site-b-20261123t0000z": {pointID("1"), "site-b"},
	} {
		if got := tests[name]; got.Point != want.point || got.Schedule.Site != want.site || len(got.Schedule.Covers) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if len(tests) != 3 {
		t.Errorf("want one test per selection and site: %+v", tests)
	}
	st := schedule(t, platform, "orders")
	cadences := []api.TestCadence{{Tier: "t1", Select: "latest", Every: "24h"}, {Tier: "t1", Select: "latest", Every: "168h", Site: "site-b"}, {Tier: "t1", Select: "random", Every: "168h", Site: "site-b"}}
	if !slices.Equal(st.RestoreTestCadences, cadences) || st.NextRestoreTest == nil || st.NextRestoreTest.Site != "" {
		t.Fatalf("cadences %+v, next %+v", st.RestoreTestCadences, st.NextRestoreTest)
	}
}

// One point due at two sites is two tests: neither covers the other. At one site its selections become one.
func TestATestCoversSelectionsOfItsOwnSiteOnly(t *testing.T) {
	platform := randomPlatform(randomTier(rule("168h", "oldest"), siteRule("168h", "site-b", "oldest", "random")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	for range 4 {
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{oldest: pointID("9"), points: []string{pointID("9")}}}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		finishTests(t, platform)
	}
	tests := restoreTests(t, platform)
	week := metav1.NewTime(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Local())
	plain, b := tests["orders-test-oldest-20261123t0000z"], tests["orders-test-oldest-site-b-20261123t0000z"]
	if len(tests) != 2 || plain.Point == "" || len(plain.Schedule.Covers) != 0 ||
		!equality.Semantic.DeepEqual(b.Schedule.Covers, []api.CoveredTest{{Select: "random", Slot: week}}) {
		t.Fatalf("%+v", tests)
	}
}

// A selection that cannot be tested says at which site.
func TestAnUnavailableTestNamesItsSite(t *testing.T) {
	platform := randomPlatform(randomTier(siteRule("24h", "site-b", "oldest")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{why: "no point stays locked long enough"}}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []api.UnavailableTest{{Select: "oldest", Site: "site-b", Rule: 1, Reason: api.ReasonNoEligiblePoint, Message: "no point stays locked long enough"}}
	if got := schedule(t, platform, "orders").UnavailableRestoreTests; !slices.Equal(got, want) {
		t.Fatalf("%+v", got)
	}
}

// siteTest is restoreEnv's restore test as the scheduler asks for it at site-b, requested at the fixture's time.
func siteTest(t *testing.T) (*env, *unstructured.Unstructured, catalogs) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	_ = unstructured.SetNestedMap(restore.Object, map[string]any{"slot": "2026-11-27T00:00:00Z", "tier": "t1", "every": "168h", "rule": int64(1), "select": "latest", "site": "site-b"}, "spec", "schedule")
	restore.SetCreationTimestamp(metav1.NewTime(e.now.Truncate(time.Second)))
	if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), restore, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cat.site = "site-b"
	return e, restore, cat
}

// The site reaches the fetch and its stream server, and the record and the DataSet's status say which copy was tested.
func TestASitesRestoreTestFetchesThereAndRecordsIt(t *testing.T) {
	e, restore, cat := siteTest(t)
	d := drillRun{t, e, restore, cat}
	d.reconcile()
	job, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(restore.GetUID()), "fetch"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	named := 0
	for _, c := range append(job.Spec.Template.Spec.InitContainers, job.Spec.Template.Spec.Containers...) {
		if args := strings.Join(append(c.Command, c.Args...), " "); strings.Contains(args, "--site site-b") {
			named++
		} else if strings.Contains(args, "--recovery-point") {
			t.Errorf("container %s reads the point without its site: %s", c.Name, args)
		}
	}
	if named != 2 {
		t.Fatalf("the fetch and its server name the site: %d do", named)
	}
	d.pass()
	if s := d.status(); s.Phase != api.Succeeded {
		t.Fatalf("%+v", s)
	}
	records, err := RestoreRecords(t.Context(), e.kube, testJournal, "shop", "orders")
	if err != nil || len(records) != 1 || records[0].Schedule["site"] != "site-b" {
		t.Fatalf("records %+v, %v", records, err)
	}
	ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders", metav1.GetOptions{})
	shown, _, _ := unstructured.NestedSlice(ds.Object, "status", "restores")
	if len(shown) != 1 || shown[0].(map[string]any)["site"] != "site-b" {
		t.Fatalf("the DataSet's status: %v", shown)
	}
}

// A copy the copier may still bring is waited for, no longer than CopyWait after the request; then the test fails as
// CopyUnavailable. A copy that arrives in time is tested. The capture site's copy, which is there all along, never is.
func TestARestoreTestWaitsForItsCopyThenFails(t *testing.T) {
	for name, unread := range map[string]error{
		"missing":     MissingPoint{errors.New("broker: 404 Not Found: no-backup")},
		"unreachable": Retryable{errors.New("broker: 502 Bad Gateway")},
	} {
		t.Run(name, func(t *testing.T) {
			e, restore, cat := siteTest(t)
			cat.unread = unread
			pass := func() (restoreStatus, error) {
				t.Helper()
				b, err := e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				r := e.runner()
				r.Catalogs, r.CopyWait = cat, time.Hour
				err = r.ReconcileRestore(t.Context(), b)
				return drillRun{t, e, restore, cat}.status(), err
			}
			requested := e.now
			e.now = requested.Add(59 * time.Minute)
			s, err := pass()
			if s.Phase != api.Running || (err != nil && !errors.Is(err, unread)) {
				t.Fatalf("before the wait's end: %+v, %v", s, err)
			}
			if c := meta.FindStatusCondition(s.Conditions, Succeeded); name == "missing" && (err != nil || c.Status != metav1.ConditionUnknown || !strings.Contains(c.Message, "site-b")) {
				t.Fatalf("a waiting test names the site it waits for: %+v, %v", c, err)
			}
			if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
				t.Fatalf("a test without its copy starts nothing: %d Jobs", len(jobs.Items))
			}
			// the clock reads whole seconds of the request
			e.now = requested.Add(time.Hour)
			if s, err = pass(); err != nil {
				t.Fatal(err)
			}
			if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase != api.Failed || c.Status != metav1.ConditionFalse || c.Reason != string(failure.CopyUnavailable) || !strings.Contains(c.Message, "site-b") {
				t.Fatalf("after the wait: %+v", s)
			}
			if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
				t.Fatalf("a failed test without its copy starts nothing: %d Jobs", len(jobs.Items))
			}
		})
	}
	t.Run("arrives in time", func(t *testing.T) {
		e, restore, cat := siteTest(t)
		d := drillRun{t, e, restore, cat}
		d.cat.unread = MissingPoint{errors.New("no-backup")}
		r := e.runner()
		r.Catalogs, r.CopyWait = d.cat, time.Hour
		b, _ := e.platform.Resource(Restores).Namespace("shop").Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		d.cat.unread = nil
		d.pass()
		if s := d.status(); s.Phase != api.Succeeded {
			t.Fatalf("%+v", s)
		}
	})
}

// A broker that refuses, as one without a key of the site does, fails the test at once with the broker's words.
func TestARestoreTestOfASiteWithoutAKeyFailsAtOnce(t *testing.T) {
	e, restore, cat := siteTest(t)
	cat.unread = errors.New("broker: 409 Conflict: the broker has no read-only key of site site-b")
	r := e.runner()
	r.Catalogs, r.CopyWait = cat, time.Hour
	if err := r.ReconcileRestore(t.Context(), restore); err != nil {
		t.Fatal(err)
	}
	s := drillRun{t, e, restore, cat}.status()
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); s.Phase != api.Failed || c.Reason != string(failure.CopyUnavailable) || !strings.Contains(c.Message, "no read-only key of site site-b") {
		t.Fatalf("%+v", s)
	}
}

// The coordinator takes no answer of another copy than the one it asked for, and tells a missing copy from a refusal.
func TestTheCoordinatorTakesNoAnswerOfAnotherSite(t *testing.T) {
	status, body := http.StatusOK, `{"run":"20261127t120000z"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := BrokerCatalogs{URL: srv.URL, TokenFile: token, HTTP: srv.Client()}
	var retry Retryable
	if _, err := b.CopyCatalog(t.Context(), "site-b", "shop", "orders", point); !errors.As(err, &retry) || !strings.Contains(err.Error(), "site-b") {
		t.Fatalf("a catalog of an earlier broker: %v", err)
	}
	if _, err := b.Chain(t.Context(), "shop", "orders", point, "site-b"); !errors.As(err, &retry) {
		t.Fatalf("a chain of an earlier broker: %v", err)
	}
	var missing MissingPoint
	status, body = http.StatusNotFound, `{"reason":"no-backup"}`
	if _, err := b.CopyCatalog(t.Context(), "site-b", "shop", "orders", point); !errors.As(err, &missing) || transient(err) {
		t.Fatalf("a missing copy: %v", err)
	}
	status, body = http.StatusConflict, `{"reason":"site-key"}`
	if _, err := b.CopyCatalog(t.Context(), "site-b", "shop", "orders", point); err == nil || errors.As(err, &missing) || transient(err) {
		t.Fatalf("a refusal: %v", err)
	}
}
