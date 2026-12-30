package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

// pickedPoints answers each random pick with its next point, the oldest with oldest, and records what was asked.
type pickedPoints struct {
	points []string
	oldest string
	why    string
	seeds  []string
	before []time.Time
	err    error
	asked  int
}

func (p *pickedPoints) PickPoint(_ context.Context, namespace, dataSet, selection, seed string, before time.Time) (string, string, error) {
	p.asked++
	if p.err != nil {
		return "", "", p.err
	}
	if p.why != "" {
		return "", p.why, nil
	}
	if selection == api.SelectOldest {
		return p.oldest, "", nil
	}
	p.seeds, p.before = append(p.seeds, seed), append(p.before, before)
	return p.points[(len(p.seeds)-1)%len(p.points)], "", nil
}

// finishTests ends every restore test there is, as its run would.
func finishTests(t *testing.T, platform *dynfake.FakeDynamicClient) {
	t.Helper()
	list, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range list.Items {
		r.Object["status"] = map[string]any{"phase": PhaseSucceeded}
		if _, err := platform.Resource(Restores).Namespace("shop").Update(t.Context(), &r, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func pointID(digit string) string { return "sha256:" + strings.Repeat(digit, 64) }

func randomTier(rules ...map[string]any) *unstructured.Unstructured {
	list := make([]any, len(rules))
	for i, r := range rules {
		list[i] = r
	}
	return object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "restoreTests": list})
}

func rule(every string, selects ...any) map[string]any {
	return map[string]any{"every": every, "select": selects}
}

func randomPlatform(objects ...kruntime.Object) *dynfake.FakeDynamicClient {
	sealed := run("orders-old", PhaseSucceeded, time.Now().Add(-1*time.Hour))
	sealed.Object["status"] = map[string]any{"phase": PhaseSucceeded, "point": map[string]any{"id": pointID("9"), "run": "b"}}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Backups: "BackupList", Tiers: "BackupTierList", BoundSets: "DataSetList", Restores: "RestoreList",
	}, append(objects, sealed)...)
}

func restoreTests(t *testing.T, platform *dynfake.FakeDynamicClient) map[string]struct {
	Point    string
	Schedule api.RunSchedule
} {
	t.Helper()
	list, err := platform.Resource(Restores).Namespace("shop").List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]struct {
		Point    string
		Schedule api.RunSchedule
	}{}
	for _, r := range list.Items {
		var spec struct {
			RecoveryPointRef struct {
				ID string `json:"id"`
			} `json:"recoveryPointRef"`
			Schedule api.RunSchedule `json:"schedule"`
		}
		if err := api.Decode(r.Object, &spec, "spec"); err != nil {
			t.Fatal(err)
		}
		out[r.GetName()] = struct {
			Point    string
			Schedule api.RunSchedule
		}{spec.RecoveryPointRef.ID, spec.Schedule}
	}
	return out
}

// A random rule's restore test restores the point the broker picks for its slot, once: a later pass, also by a
// restarted coordinator, keeps it, and the next slot picks anew. A data set's restore tests run one after the other.
func TestARandomRulePicksItsPointOncePerSlot(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "latest", "random")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	points := &pickedPoints{points: []string{pointID("1"), pointID("2"), pointID("3")}}
	pass := func() {
		t.Helper()
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: points}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	pass()
	pass()
	tests := restoreTests(t, platform)
	if len(tests) != 1 || tests["orders-test-latest-20261127t0000z"].Point != pointID("9") {
		t.Fatalf("the newest point's test runs first, and alone: %+v", tests)
	}
	finishTests(t, platform)
	pass()
	finishTests(t, platform)
	pass()
	tests = restoreTests(t, platform)
	got := tests["orders-test-random-20261127t0000z"]
	if len(tests) != 2 || got.Point == "" || got.Schedule.Select != "random" || got.Schedule.Rule != 1 || got.Schedule.Every != "24h" {
		t.Fatalf("then the random one of the picked point: %+v", tests)
	}
	slot := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	seed := points.seeds[0]
	for i, s := range points.seeds {
		if s != seed || !points.before[i].Equal(slot) || !strings.Contains(s, "ds-orders") {
			t.Fatalf("every pick of a slot has its seed, which names the data set, and its start: %v %v", points.seeds, points.before)
		}
	}
	picks := len(points.seeds)
	pass()
	if len(points.seeds) != picks {
		t.Fatalf("a slot whose test exists picks nothing: %v", points.seeds)
	}
	now = now.Add(24 * time.Hour)
	pass()
	finishTests(t, platform)
	pass()
	if got := restoreTests(t, platform)["orders-test-random-20261128t0000z"]; got.Point == "" || points.seeds[len(points.seeds)-1] == seed {
		t.Fatalf("the next slot picks anew: %+v %v", got, points.seeds)
	}
}

// Selections that come to the same point are tested once, and the one test says it covers both, so a data set with one
// kept point is not restored twice.
func TestSelectionsOfTheSamePointAreTestedOnce(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "latest"), rule("168h", "oldest", "random")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	for range 3 {
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now },
			Points: &pickedPoints{oldest: pointID("9"), points: []string{pointID("9")}}}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		finishTests(t, platform)
		now = now.Add(time.Minute)
	}
	tests := restoreTests(t, platform)
	week := metav1.NewTime(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC).Local())
	day := metav1.NewTime(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC).Local())
	if len(tests) != 1 {
		t.Fatalf("one point, one test: %+v", tests)
	}
	// named after the selection whose slot lasts longest, which keeps the Restore while any of its slots runs
	got := tests["orders-test-oldest-20261123t0000z"]
	want := []api.CoveredTest{{Select: "random", Slot: week}, {Select: "latest", Slot: day}}
	if got.Schedule.Select != "oldest" || !equality.Semantic.DeepEqual(got.Schedule.Covers, want) {
		t.Fatalf("the test covers all three selections: %+v", tests)
	}
}

// A point that cannot be picked, or a selection this build cannot run, shows on the DataSet and keeps no other test.
func TestARestoreTestThatCannotRunShowsOnTheDataSet(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "oldest"), rule("24h", "latest", "median")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	points := &pickedPoints{why: "no point stays locked long enough", oldest: pointID("1")}
	pass := func() []api.UnavailableTest {
		t.Helper()
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: points}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		return schedule(t, platform, "orders").UnavailableRestoreTests
	}
	want := []api.UnavailableTest{
		{Select: "median", Rule: 2, Reason: api.ReasonUnsupportedSelection, Message: `this build of the platform cannot run the selection "median"`},
		{Select: "oldest", Rule: 1, Reason: api.ReasonNoEligiblePoint, Message: "no point stays locked long enough"},
	}
	if got := pass(); !slices.Equal(got, want) {
		t.Fatalf("unavailable %+v", got)
	}
	if tests := restoreTests(t, platform); len(tests) != 1 || tests["orders-test-latest-20261127t0000z"].Point != pointID("9") {
		t.Fatalf("want the latest test alone: %+v", tests)
	}
	// while another test runs nothing is picked, and what is known stays
	if got := pass(); !slices.Equal(got, want) {
		t.Fatalf("unavailable while a test runs %+v", got)
	}
	finishTests(t, platform)
	points.why = ""
	if got := pass(); !slices.Equal(got, want[:1]) {
		t.Fatalf("a point that qualifies again clears its entry: %+v", got)
	}
	if got := restoreTests(t, platform)["orders-test-oldest-20261127t0000z"]; got.Point != pointID("1") {
		t.Fatalf("the oldest point's test: %+v", got)
	}
}

// A pick that fails fails the pass, to be tried again, and keeps no other rule from its test; nor does a test the
// cluster refuses.
func TestAFailedPickOrRefusalLeavesTheOtherTestsRunning(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "random"), rule("24h", "latest")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{err: errors.New("the broker is away")}}
	if err := s.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), "the broker is away") {
		t.Fatalf("want the pick's error, got %v", err)
	}
	if tests := restoreTests(t, platform); len(tests) != 1 || tests["orders-test-latest-20261127t0000z"].Point != pointID("9") {
		t.Fatalf("want the latest test alone: %+v", tests)
	}

	platform = randomPlatform(randomTier(rule("24h", "latest", "oldest")), registered("orders", "t1", "Registered"))
	platform.PrependReactor("create", "restores", func(a kt.Action) (bool, kruntime.Object, error) {
		if name := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured).GetName(); strings.Contains(name, "latest") {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: g, Resource: "restores"}, name, errors.New("refused"))
		}
		return false, nil, nil
	})
	s = &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{oldest: pointID("1")}}
	if err := s.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if tests := restoreTests(t, platform); len(tests) != 1 || tests["orders-test-oldest-20261127t0000z"].Point != pointID("1") {
		t.Fatalf("a refused test blocks no other: %+v", tests)
	}
}

// The DataSet says how often each selection of its tier's rules is tested, the shortest cadence of each, only where a
// rule selects more than the newest point; the next restore test is the soonest of any.
func TestTheSchedulerRecordsEachSelectionsCadence(t *testing.T) {
	for name, tc := range map[string]struct {
		rules []map[string]any
		want  []api.TestCadence
		next  string
	}{
		"latest only": {[]map[string]any{rule("24h", "latest")}, nil, "latest"},
		"both": {[]map[string]any{rule("168h", "random"), rule("24h", "latest"), rule("72h", "random")},
			[]api.TestCadence{{Tier: "t1", Select: "latest", Every: "24h"}, {Tier: "t1", Select: "random", Every: "72h"}}, "latest"},
		"oldest only": {[]map[string]any{rule("24h", "oldest")}, []api.TestCadence{{Tier: "t1", Select: "oldest", Every: "24h"}}, "oldest"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := randomPlatform(randomTier(tc.rules...), registered("orders", "t1", "Registered"))
			now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
			s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: &pickedPoints{points: []string{pointID("1")}, oldest: pointID("2")}}
			if err := s.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			st := schedule(t, platform, "orders")
			if !slices.Equal(st.RestoreTestCadences, tc.want) || st.NextRestoreTest == nil || st.NextRestoreTest.Select != tc.next {
				t.Fatalf("cadences %+v, next %+v", st.RestoreTestCadences, st.NextRestoreTest)
			}
		})
	}
}

// An external data set's random test restores a ready point of its own store from its policy's listing in the
// journal, chosen by the same seed at every pass.
func TestARandomRuleOfExternalPointsPicksFromTheListing(t *testing.T) {
	tier := object(g, "BackupTier", "", "t1", map[string]any{"captureEvery": "6h", "externalPoints": map[string]any{"restoreTests": []any{rule("24h", "random"), rule("168h", "oldest")}}})
	ds := registered("snapshots", "t1", "Registered")
	ds.SetLabels(map[string]string{LabelExternalPolicy: "snapshots"})
	ds.SetAnnotations(map[string]string{AnnotationExternalTier: "t1", AnnotationExternalResource: "db-1"})
	_ = unstructured.SetNestedField(ds.Object, "External", "spec", "points")
	_ = unstructured.SetNestedMap(ds.Object, map[string]any{"newestPoint": "newest"}, "status", "external")
	platform := randomPlatform(tier, ds)
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	old := now.Add(-72 * time.Hour)
	listing := externalpoints.Listing{Points: []externalpoints.Point{
		{ID: "a", Resource: "db-1", Ready: true, Created: old},
		{ID: "b", Resource: "db-1", Ready: true, Created: old.Add(time.Hour)},
		{ID: "unready", Resource: "db-1", Created: old},
		{ID: "other", Resource: "db-2", Ready: true, Created: old},
		{ID: "expiring", Resource: "db-1", Ready: true, Created: old, Expires: now.Add(time.Minute)},
	}}
	kube := kubefake.NewSimpleClientset(&core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testJournal, Name: listingName("snapshots")},
		BinaryData: map[string][]byte{listingKey: packed(t, listing.Points)},
	})
	seen := map[string]bool{}
	for day := range 32 {
		at := now.Add(time.Duration(day) * 24 * time.Hour)
		for range 2 {
			s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Kube: coordinatorAPI.Kube(kube), Journal: testJournal, Now: func() time.Time { return at }}
			if err := s.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			finishTests(t, platform)
		}
	}
	for name, test := range restoreTests(t, platform) {
		if strings.Contains(name, "-oldest-") && test.Point != "a" {
			t.Fatalf("the oldest ready point is a: %s %+v", name, test)
		}
	}
	for _, test := range restoreTests(t, platform) {
		seen[test.Point] = true
	}
	if len(seen) != 2 || !seen["a"] || !seen["b"] {
		t.Fatalf("only the ready points of the data set's own store that do not expire soon: %v", seen)
	}
}

func packed(t *testing.T, points []externalpoints.Point) []byte {
	t.Helper()
	raw, err := json.Marshal(points)
	if err != nil {
		t.Fatal(err)
	}
	out, err := packJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The status keeps the newest restore test of each selection however many tests of the newest point follow it, and
// says what it selected, also where one test covered several.
func TestTheStatusKeepsTheNewestRestoreTestOfEachSelection(t *testing.T) {
	at := time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)
	record := func(name string, i int, schedule map[string]any) RestoreRecord {
		return RestoreRecord{Restore: name, Mode: "drill", Phase: "Failed", Finished: stamp(at.Add(time.Duration(i) * time.Hour)), Schedule: schedule}
	}
	records := []RestoreRecord{
		record("orders-test-oldest", 0, map[string]any{"select": "oldest", "covers": []any{map[string]any{"select": "latest"}}}),
		record("orders-test-random", 1, map[string]any{"select": "random"}),
	}
	for i := range shownRestores + 2 {
		records = append(records, record(fmt.Sprintf("orders-test-latest-%d", i), i+2, map[string]any{"select": "latest"}))
	}
	shown := shownRecords(records)
	if shown[0].Restore != "orders-test-oldest" || !slices.Equal(summaryOf(shown[0]).Selects, []string{"oldest", "latest"}) ||
		shown[1].Restore != "orders-test-random" || !slices.Equal(summaryOf(shown[1]).Selects, []string{"random"}) {
		t.Fatalf("the newest oldest and random restore tests went from the status: %+v", shown[:2])
	}
	if s := summaryOf(shown[2]); s.Selects != nil {
		t.Fatalf("a test of the newest point is the plain restore test: %+v", s)
	}
	// the newest test at each site stays as well, however many of the capture site's follow it
	shown = shownRecords(append([]RestoreRecord{record("orders-test-latest-site-b", -1, map[string]any{"select": "latest", "site": "site-b"})}, records...))
	if s := summaryOf(shown[0]); s.Restore != "orders-test-latest-site-b" || s.Site != "site-b" || s.Selects != nil {
		t.Fatalf("the newest restore test at site-b went from the status: %+v", shown[0])
	}
	// only the scheduler writes a select, so covers without one says nothing
	if got := summaryOf(record("x", 0, map[string]any{"covers": []any{map[string]any{"select": "oldest"}}})); got.Selects != nil {
		t.Fatalf("a person's covers counted: %+v", got)
	}
}

// A pick that fails shows on the DataSet until one succeeds, with a message that carries nothing of the error, such as a
// URL; the pass says so, and the broker is asked again only after a while, not at every pass.
func TestAFailedPickShowsOnTheDataSetAndIsRetriedLater(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		message string
	}{
		"the broker is unreachable": {Retryable{errors.New(`Post "http://broker.example/v1/pick?signature=secret": refused`)},
			"the point could not be picked: the broker or the listing could not be read; the coordinator's log says why"},
		"the point cannot be read": {UnreadablePoint("the manifest of the point of run 20261101t000000z cannot be read"),
			"the manifest of the point of run 20261101t000000z cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			platform := randomPlatform(randomTier(rule("24h", "oldest")), registered("orders", "t1", "Registered"))
			now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
			points := &pickedPoints{err: tc.err, oldest: pointID("1")}
			s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: points}
			want := []api.UnavailableTest{{Select: "oldest", Rule: 1, Reason: api.ReasonPickFailed, Message: tc.message}}
			if err := s.Pass(t.Context()); err == nil || !strings.Contains(err.Error(), tc.err.Error()) {
				t.Fatalf("the pass says why: %v", err)
			}
			for range 3 {
				now = now.Add(15 * time.Second)
				if err := s.Pass(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := schedule(t, platform, "orders").UnavailableRestoreTests; !slices.Equal(got, want) {
					t.Fatalf("unavailable %+v", got)
				}
			}
			if points.asked != 1 || len(restoreTests(t, platform)) != 0 {
				t.Fatalf("asked %d times", points.asked)
			}
			now = now.Add(pickRetry)
			points.err = nil
			if err := s.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := schedule(t, platform, "orders").UnavailableRestoreTests; got != nil || len(restoreTests(t, platform)) != 1 {
				t.Fatalf("a pick that succeeds clears the entry: %+v", got)
			}
		})
	}
}

// A restore test that never ends, such as one whose target cannot be removed, holds the others back, but the newest
// point's test only for a quarter of its slot.
func TestATestThatHangsDoesNotHoldBackTheNewestPointsTest(t *testing.T) {
	platform := randomPlatform(randomTier(rule("24h", "latest"), rule("168h", "oldest", "random")), registered("orders", "t1", "Registered"))
	now := time.Date(2026, 11, 27, 13, 47, 0, 0, time.UTC)
	points := &pickedPoints{oldest: pointID("1"), points: []string{pointID("2")}}
	pass := func(at time.Time) int {
		t.Helper()
		now = at
		s := &Scheduler{Platform: coordinatorAPI.Dynamic(platform), Now: func() time.Time { return now }, Points: points}
		if err := s.Pass(t.Context()); err != nil {
			t.Fatal(err)
		}
		return len(restoreTests(t, platform))
	}
	pass(now) // the newest point's
	finishTests(t, platform)
	if got := pass(now); got != 2 {
		t.Fatalf("then the oldest, which never ends: %d", got)
	}
	day := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	if got := pass(day.Add(5 * time.Hour)); got != 2 {
		t.Fatalf("the next day's test waits at first: %d", got)
	}
	if got := pass(day.Add(6 * time.Hour)); got != 3 || restoreTests(t, platform)["orders-test-latest-20261128t0000z"].Point != pointID("9") {
		t.Fatalf("after a quarter of its slot it starts beside the hanging one: %+v", restoreTests(t, platform))
	}
	// and one of its own that hangs holds back the next one no longer either
	if got := pass(day.Add(30 * time.Hour)); got != 4 {
		t.Fatalf("the day after: %d", got)
	}
}
