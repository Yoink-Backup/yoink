package coordinator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/failure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// closes gives the fake provider's procedure a close action: it deletes the copy's public endpoint and reads the copy
// again into the file externalPoints.copy.state names.
func closes(spec map[string]any) {
	spec["actions"].(map[string]any)["close"] = []any{
		map[string]any{"exec": []any{"cli", "endpoint", "delete-public", "$(copy.id)", "region=$(point.location)"}},
		map[string]any{"exec": []any{"cli", "instance", "get", "$(copy.id)"}, "stdout": map[string]any{"file": "/work/ready.json"}},
	}
}

// listsCopies lets the fake provider's list action show the copies restores made.
func listsCopies(spec map[string]any) {
	spec["externalPoints"].(map[string]any)["copies"] = map[string]any{"from": "instances.json", "id": "id", "name": "name", "public": map[string]any{"items": "endpoints", "path": "public"}}
}

// publicCopy is the copy as a restore reports it while nothing showed it reachable only privately.
func (e *copyRestoreEnv) publicCopy() *externalpoints.Copy {
	return &externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Created: e.now, ShownPublic: e.now, Outputs: map[string]string{"host": "203.0.113.7"}}
}

// toPublicCopy moves a Restore to the end of its restore Job, which reports a copy that is still public.
func (e *copyRestoreEnv) toPublicCopy(ok bool) restoreStatus {
	e.t.Helper()
	e.move()
	e.listed()
	e.move()
	report := externalpoints.RunReport{Copy: e.publicCopy()}
	if !ok {
		report.Failed = &externalpoints.StepFailure{Step: "restore-2", Message: "cli: exit status 3"}
	}
	e.end("restore", ok, runReport(e.t, report))
	return e.move()
}

func (e *copyRestoreEnv) openCopies() []ExternalCopy {
	e.t.Helper()
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(e.t.Context(), "orders-snapshots", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	var st struct {
		OpenCopies []ExternalCopy `json:"openCopies"`
	}
	raw, _, _ := unstructured.NestedMap(ds.Object, "status", "external")
	_ = api.Decode(map[string]any{"external": raw}, &st, "external")
	return st.OpenCopies
}

func (e *copyRestoreEnv) condition(kind string) (status, message string) {
	e.t.Helper()
	ds, err := e.platform.Resource(BoundSets).Namespace("shop").Get(e.t.Context(), "orders-snapshots", metav1.GetOptions{})
	if err != nil {
		e.t.Fatal(err)
	}
	conditions, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions")
	for _, c := range conditions {
		if m := c.(map[string]any); m["type"] == kind {
			return m["status"].(string), m["message"].(string)
		}
	}
	return "", ""
}

// A beside whose restore failed keeps its copy for the person, but not on a public endpoint: the procedure's close
// action runs with the restore credential and the copy's ID behind the release's guard, and once the file its steps
// wrote again shows the copy private, the copy stays, with the seconds it was exposed.
func TestAKeptCopyThatIsStillPublicIsClosed(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeBeside, closes)
	st := e.toPublicCopy(false)
	if st.Phase != api.Running || stepState(st, "close") != api.Running || st.External.PublicSince == "" || !strings.Contains(st.cause(), "restore-2 failed") {
		t.Fatalf("status: %s %q %+v", st.Phase, st.cause(), st.External)
	}
	job := e.job("close")
	steps := plans(t, job)
	if credentialOf(job) != "provider-restorer" || len(steps) != 2 || steps[0].Action != externalpoints.ActionClose || steps[0].CopyID != "copy-1" || steps[0].CopyName != restoreCopy ||
		strings.Join(steps[0].Exec, " ") != "cli endpoint delete-public copy-1 region=region-a" || steps[1].Stdout != "/work/ready.json" {
		t.Fatalf("the close Job: %s %+v", credentialOf(job), steps)
	}
	if report := job.Spec.Template.Spec.Containers[0].Env[0].Value; !strings.Contains(report, `"copyID":"copy-1"`) || !strings.Contains(report, `"from":"ready.json"`) {
		t.Fatalf("the close Job's report: %s", report)
	}
	e.now = e.now.Add(3 * time.Minute)
	e.end("close", true, runReport(t, externalpoints.RunReport{Copy: &externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Outputs: map[string]string{"host": "copy-1.private.example"}}}))
	st = e.move()
	x := st.External
	if st.Phase != api.Failed || x.Closed == "" || x.Copy.Public || x.PublicSince != "" || x.Released != "" || x.Unreleased != "" || x.ExposedSeconds == nil || *x.ExposedSeconds != 180 ||
		x.Copy.Outputs["host"] != "copy-1.private.example" || !strings.Contains(st.Conditions[0].Message, "its public access was closed") {
		t.Fatalf("status: %s %+v %+v", st.Phase, x, st.Conditions)
	}
	if names := strings.Join(e.jobNames(), " "); strings.Contains(names, "release") {
		t.Fatalf("a closed copy was released: %s", names)
	}
	if open := e.openCopies(); len(open) != 0 {
		t.Fatalf("a copy kept in private is none to warn of: %+v", open)
	}
}

// A copy that is not shown reachable only privately when its restore ends is never kept: without a close action, with
// one that fails or with one that leaves the copy public, and however the restore ended, a beside's copy is released
// like a restore test's, and the Restore says that it failed to keep it.
func TestAKeptCopyThatCannotBeClosedIsReleased(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(map[string]any)
		ok     bool
		close  func(e *copyRestoreEnv)
		stop   bool
	}{
		"a failed restore, no close action":  {nil, false, nil, false},
		"a public copy, no close action":     {nil, true, nil, false},
		"a stopped restore, no close action": {nil, true, nil, true},
		"a close that fails":                 {closes, false, func(e *copyRestoreEnv) { e.end("close", false, "") }, false},
		"a close that leaves the copy public": {closes, false, func(e *copyRestoreEnv) {
			e.end("close", true, runReport(e.t, externalpoints.RunReport{Copy: &externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true}}))
		}, false},
		"a close that reports another copy": {closes, false, func(e *copyRestoreEnv) {
			e.end("close", true, runReport(e.t, externalpoints.RunReport{Copy: &externalpoints.Copy{ID: "copy-2", Name: restoreCopy}}))
		}, false},
		"a verified copy that stayed public": {func(spec map[string]any) { spec["externalPoints"].(map[string]any)["allowPublicVerify"] = true }, true,
			func(e *copyRestoreEnv) { e.end("verify", true, "") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeBeside, tc.change)
			if tc.stop {
				e.move()
				e.listed()
				e.move()
				obj := e.restore()
				_ = unstructured.SetNestedMap(obj.Object, map[string]any{"reason": "not needed any more"}, "spec", "stop")
				if _, err := e.platform.Resource(Restores).Namespace("shop").Update(t.Context(), obj, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.publicCopy()}))
				e.move()
			} else {
				e.toPublicCopy(tc.ok)
			}
			if tc.close != nil {
				tc.close(e)
			}
			st := e.move()
			if st.Phase != api.Running || stepState(st, "release") != api.Running {
				t.Fatalf("status: %s %+v %v", st.Phase, st.Steps, e.jobNames())
			}
			if rel := plans(t, e.job("release-1")); rel[0].CopyID != "copy-1" {
				t.Fatalf("the release: %+v", rel)
			}
			e.end("release-1", true, "")
			st = e.move()
			want := api.Failed
			if tc.stop {
				want = api.RunStopped
			}
			if st.Phase != want || st.External.Released == "" || st.External.PublicSince != "" || st.Conditions[0].Status != metav1.ConditionFalse || !strings.Contains(st.Conditions[0].Message, "The copy was removed") {
				t.Fatalf("status: %s %+v %+v", st.Phase, st.External, st.Conditions)
			}
			if tc.ok && !tc.stop && st.Conditions[0].Reason != string(failure.TargetNotIsolated) {
				t.Fatalf("outcome: %+v", st.Conditions[0])
			}
			if open := e.openCopies(); len(open) != 0 {
				t.Fatalf("open copies: %+v", open)
			}
		})
	}
}

// findListing is the listing a look for a lost copy reads: the copies the fake provider lists.
func findListing(t *testing.T, copies ...externalpoints.ListedCopy) string {
	t.Helper()
	var b bytes.Buffer
	if err := externalpoints.WriteReport(externalpoints.Listing{Copies: copies}, &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A copy whose restore Job died without a report is looked for with the list action, by the name the coordinator gave
// it, and then released by the ID the listing holds; the store's own resource under that name is never released.
func TestACopyTheRestoreDidNotReportIsFoundByItsNameAndReleased(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, listsCopies)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, "")
	st := e.move()
	if st.Phase != api.Running || stepState(st, "find") != api.Running || st.External.FindAttempts != 1 || !strings.Contains(st.cause(), "ended without a report") {
		t.Fatalf("status: %s %q %+v", st.Phase, st.cause(), st.External)
	}
	if find := e.job("find-1"); credentialOf(find) != "provider-lister" {
		t.Fatalf("the look's credential: %s", credentialOf(find))
	}
	// the copy is not listed yet: the next look follows after its time
	e.end("find-1", true, findListing(t, externalpoints.ListedCopy{ID: "copy-9", Name: "yoink-copy-ffffffffffff", Public: true}))
	if st = e.move(); st.Phase != api.Running || st.External.Copy != nil || st.External.Unreleased == "" || slices.Contains(e.jobNames(), shortName(restoreUID, "x-find-2")) {
		t.Fatalf("status: %s %+v %v", st.Phase, st.External, e.jobNames())
	}
	e.now = e.now.Add(11 * time.Minute)
	if st = e.move(); st.External.FindAttempts != 2 {
		t.Fatalf("status: %+v", st.External)
	}
	e.end("find-2", true, findListing(t, externalpoints.ListedCopy{ID: "copy-9", Name: "yoink-copy-ffffffffffff", Public: true}, externalpoints.ListedCopy{ID: "copy-7", Name: restoreCopy, Public: true}))
	st = e.move()
	if st.External.Copy == nil || st.External.Copy.ID != "copy-7" || !st.External.Copy.Public || st.External.Unreleased != "" || stepState(st, "release") != api.Running {
		t.Fatalf("status: %+v %+v", st.External, st.Steps)
	}
	if rel := plans(t, e.job("release-1")); rel[0].CopyID != "copy-7" || rel[0].CopyName != restoreCopy {
		t.Fatalf("the release: %+v", rel)
	}
	e.end("release-1", true, "")
	if st = e.move(); st.Phase != api.Failed || st.External.Released == "" || st.External.PublicSince != "" || len(e.openCopies()) != 0 {
		t.Fatalf("status: %s %+v %+v", st.Phase, st.External, e.openCopies())
	}

	// what the listing holds under the copy's name with the store's own ID is no copy
	e = newCopyRestoreEnv(t, api.ModeDrill, listsCopies)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, "")
	e.move()
	e.end("find-1", true, findListing(t, externalpoints.ListedCopy{ID: "instance-1", Name: restoreCopy, Public: true}))
	st = e.move()
	if st.Phase != api.Failed || st.External.Copy != nil || !strings.Contains(st.External.Unreleased, "never released") || strings.Contains(strings.Join(e.jobNames(), " "), "release") {
		t.Fatalf("status: %s %+v %v", st.Phase, st.External, e.jobNames())
	}
}

// A copy that no listing holds an hour after its restore steps ended was never made: the Restore ends without a
// warning. Restore steps that failed before they reported a copy are looked after the same way.
func TestACopyThatIsNotListedAnHourAfterItsRestoreWasNeverMade(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, listsCopies)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, runReport(t, externalpoints.RunReport{Failed: &externalpoints.StepFailure{Step: "restore-1", Message: "cli was ended after its 600 seconds"}}))
	st := e.move()
	if !strings.Contains(st.External.Unreleased, "a copy named "+restoreCopy+" may exist") || st.External.PublicSince == "" {
		t.Fatalf("status: %+v", st.External)
	}
	for attempt := 1; attempt <= 8; attempt++ {
		name := "find-" + string(rune('0'+attempt))
		if !slices.Contains(e.jobNames(), shortName(restoreUID, "x-"+name)) {
			t.Fatalf("no look %d: %v", attempt, e.jobNames())
		}
		// one look fails on the way: it counts as none
		if attempt == 2 {
			e.end(name, false, "")
		} else {
			e.end(name, true, findListing(t))
		}
		if st = e.move(); st.Phase != api.Running {
			break
		}
		e.now = e.now.Add(11 * time.Minute)
		st = e.move()
	}
	if st.Phase != api.Failed || st.External.Unreleased != "" || st.External.PublicSince != "" || st.External.FindAttempts != 7 || len(e.openCopies()) != 0 ||
		!strings.Contains(st.cause(), "restore-1 failed") {
		t.Fatalf("status: %s %q %+v %+v", st.Phase, st.cause(), st.External, e.openCopies())
	}
}

// A data set says while a copy of its points is not shown reachable only privately, and for how long: from the start
// of the restore steps, not only once the restore ended.
func TestTheDataSetSaysWhileACopyIsPublic(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	e.now = e.now.Add(4 * time.Minute)
	e.pass()
	if st, message := e.condition(ConditionCopyPublic); st != "True" || !strings.Contains(message, "orders-snapshots-test") ||
		!strings.Contains(e.series(), `yoink_external_copies_public{dataset="shop/orders-snapshots"} 1`) ||
		!strings.Contains(e.series(), `yoink_external_copy_public_seconds{dataset="shop/orders-snapshots"} 240`) ||
		!strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("public: %s %s\n%s", st, message, e.series())
	}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: e.privateCopy()}))
	e.move()
	e.pass()
	if st, _ := e.condition(ConditionCopyPublic); st != "False" || !strings.Contains(e.series(), `yoink_external_copies_public{dataset="shop/orders-snapshots"} 0`) ||
		!strings.Contains(e.series(), `yoink_external_copy_public_seconds{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("private: %s\n%s", st, e.series())
	}
	if st, _ := e.condition(ConditionCopyUnreleased); st != "" {
		t.Fatalf("a running restore test's copy counts as left: %s", st)
	}
}

// Deleting a Restore never drops the warning of its copy: the data set keeps it from the journal's record, for a
// Restore that ended with a copy it could not release and for one deleted while it ran, until a person confirms that
// the copy is gone by naming it in the DataSet's annotation.
func TestADeletedRestoresCopyStaysOnTheDataSet(t *testing.T) {
	for name, running := range map[string]bool{"a finished Restore": false, "a running Restore": true} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, nil)
			e.move()
			e.listed()
			e.move()
			if !running {
				e.end("restore", false, "")
				if st := e.move(); st.Phase != api.Failed || st.External.Unreleased == "" {
					t.Fatalf("status: %s %+v", st.Phase, st.External)
				}
			}
			e.pass()
			wantLeft := "1"
			if running {
				wantLeft = "0"
			}
			if !strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} `+wantLeft) {
				t.Fatalf("before the delete:\n%s", e.series())
			}
			if err := e.platform.Resource(Restores).Namespace("shop").Delete(t.Context(), "orders-snapshots-test", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			e.now = e.now.Add(20 * time.Minute)
			e.pass()
			open := e.openCopies()
			if len(open) != 1 || open[0].CopyName != restoreCopy || open[0].Restore != "orders-snapshots-test" || open[0].PublicSince == "" {
				t.Fatalf("open copies: %+v", open)
			}
			left, message := e.condition(ConditionCopyUnreleased)
			public, _ := e.condition(ConditionCopyPublic)
			if left != "True" || public != "True" || !strings.Contains(message, "orders-snapshots-test") || !strings.Contains(message, AnnotationCopiesGone) ||
				!strings.Contains(e.series(), `yoink_external_copies_unreleased{dataset="shop/orders-snapshots"} 1`) ||
				!strings.Contains(e.series(), `yoink_external_copies_public{dataset="shop/orders-snapshots"} 1`) ||
				!strings.Contains(e.series(), `yoink_external_copy_public_seconds{dataset="shop/orders-snapshots"} 1200`) {
				t.Fatalf("after the delete: %s %s %s\n%s", left, public, message, e.series())
			}
			// a person removed the copy at its maker and says so
			ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
			annotations := ds.GetAnnotations()
			annotations[AnnotationCopiesGone] = "yoink-copy-000000000000, " + restoreCopy
			ds.SetAnnotations(annotations)
			if _, err := e.platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			e.pass()
			left, _ = e.condition(ConditionCopyUnreleased)
			public, _ = e.condition(ConditionCopyPublic)
			records, err := ExternalCopies(t.Context(), e.kube, testJournal, "shop", "orders-snapshots")
			if left != "False" || public != "False" || len(e.openCopies()) != 0 || err != nil || len(records) != 1 || records[0].ConfirmedGone == "" || records[0].CopyName != restoreCopy ||
				!strings.Contains(e.series(), `yoink_external_copies_public{dataset="shop/orders-snapshots"} 0`) {
				t.Fatalf("confirmed: %s %s %+v %+v", left, public, e.openCopies(), records)
			}
		})
	}
	// a copy whose Restore still runs is the Restore's to deal with: naming it confirms nothing
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	ds, _ := e.platform.Resource(BoundSets).Namespace("shop").Get(t.Context(), "orders-snapshots", metav1.GetOptions{})
	annotations := ds.GetAnnotations()
	annotations[AnnotationCopiesGone] = restoreCopy
	ds.SetAnnotations(annotations)
	if _, err := e.platform.Resource(BoundSets).Namespace("shop").Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e.pass()
	if open := e.openCopies(); len(open) != 1 {
		t.Fatalf("open copies: %+v", open)
	}
}

// A copy's exposure counts from the state its steps observed, not from the start of the restore steps: 0 while no
// state showed the copy public, from the end of the step whose state first did, and 0 again once the copy is released.
// The restore's record is the same measure summed: the stretches the restore steps closed and the one still open until
// the release.
func TestACopysExposureFollowsTheStateItsStepsObserved(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	e.now = e.now.Add(4 * time.Minute)
	e.pass()
	const series = `yoink_external_copy_exposed_seconds{dataset="shop/orders-snapshots"} `
	if !strings.Contains(e.series(), series+"0") {
		t.Fatalf("a copy no state showed public:\n%s", e.series())
	}
	// the restore steps showed the copy public a minute ago, and it is still public at their end
	public := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Created: e.now.Add(-4 * time.Minute), ShownPublic: e.now.Add(-time.Minute), ExposedSeconds: 30}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &public}))
	e.move()
	e.now = e.now.Add(30 * time.Second)
	e.pass()
	if !strings.Contains(e.series(), series+"90") || !strings.Contains(e.series(), `yoink_external_copy_public_seconds{dataset="shop/orders-snapshots"} 270`) {
		t.Fatalf("a copy a state showed public:\n%s", e.series())
	}
	e.end("release-1", true, "")
	st := e.move()
	e.pass()
	if !strings.Contains(e.series(), series+"0") {
		t.Fatalf("a released copy:\n%s", e.series())
	}
	if x := st.External; x.ExposedSeconds == nil || *x.ExposedSeconds != 120 || x.Released == "" {
		t.Fatalf("the record of a copy exposed 30 seconds within its steps and 90 after them: %+v", x)
	}
}

// A copy whose steps restricted its access list to the allowed addresses is recorded with the time they showed it
// admitting more, such as the allow-all list a maker gives a copy when it is ready, not with the time it was reachable.
func TestARestrictedCopyIsRecordedWithTheTimeItAdmittedMore(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	restricted := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true, Created: e.now.Add(-4 * time.Minute), ExposedSeconds: 14,
		Outputs: map[string]string{"host": "203.0.113.7"}}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &restricted}))
	st := e.move()
	e.pass()
	if x := st.External; x.ExposedSeconds == nil || *x.ExposedSeconds != 14 || x.ExposedSince != "" ||
		!strings.Contains(e.series(), `yoink_external_copy_exposed_seconds{dataset="shop/orders-snapshots"} 0`) {
		t.Fatalf("a restricted copy: %+v\n%s", x, e.series())
	}
}

// A release of a copy that is still public is tried again after a minute, not after the ten a private one waits: the
// guard before it stays, so each attempt still inspects the copy first.
func TestAPublicCopysReleaseIsTriedAgainWithinAMinute(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, nil)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, runReport(t, externalpoints.RunReport{Copy: e.publicCopy(), Failed: &externalpoints.StepFailure{Step: "restore-2", Message: "cli: exit status 3"}}))
	e.move()
	e.end("release-1", false, "")
	e.move()
	e.now = e.now.Add(30 * time.Second)
	if e.move(); slices.Contains(e.jobNames(), shortName(restoreUID, "x-release-2")) {
		t.Fatal("a release attempt started before its time")
	}
	e.now = e.now.Add(31 * time.Second)
	if st := e.move(); st.External.ReleaseAttempts != 2 || containers(e.job("release-2")) != "inspect-1 release-1" {
		t.Fatalf("status: %+v", st.External)
	}
}

// A copy that a release could not remove, such as because its inspect finds no such object any more, counts as gone
// once the list action's output, where the procedure says it shows copies, holds no copy of its name: a copy a person
// deleted at its maker closes. A listing that still holds it leaves it to the next attempt.
func TestACopyTheListingNoLongerHoldsIsGone(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, listsCopies)
	e.move()
	e.listed()
	e.move()
	e.end("restore", false, runReport(t, externalpoints.RunReport{Copy: e.publicCopy(), Failed: &externalpoints.StepFailure{Step: "restore-2", Message: "cli: exit status 3"}}))
	e.move()
	e.end("release-1", false, "") // the inspect found no object of the copy's ID
	e.move()
	st := e.move()
	if !slices.Contains(e.jobNames(), shortName(restoreUID, "x-gone-1")) || st.External.Released != "" {
		t.Fatalf("no look whether the copy is gone: %v %+v", e.jobNames(), st.External)
	}
	// the listing still holds it: the next release attempt follows
	e.end("gone-1", true, findListing(t, externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true}))
	e.move()
	e.now = e.now.Add(61 * time.Second)
	if st = e.move(); st.External.ReleaseAttempts != 2 || st.External.Released != "" {
		t.Fatalf("status: %+v", st.External)
	}
	e.end("release-2", false, "")
	e.move()
	e.move()
	// now the listing holds no copy of its name: it is gone, and the restore test ends with it released
	e.end("gone-2", true, findListing(t, externalpoints.ListedCopy{ID: "copy-7", Name: "yoink-copy-ffffffffffff"}))
	st = e.move()
	if st.Phase != api.Failed || st.External.Released == "" || st.External.Unreleased != "" || st.External.PublicSince != "" || len(e.openCopies()) != 0 ||
		!strings.Contains(stepMessage(st, "release"), "no longer lists") {
		t.Fatalf("status: %s %+v %v", st.Phase, st.External, st.Steps)
	}
}

func stepMessage(st restoreStatus, name string) string {
	for _, s := range st.Steps {
		if s.Name == name {
			return s.Message
		}
	}
	return ""
}

// polled ends the policy's own poll Job that runs, as the Job controller would, with a listing of these copies.
func (e *copyRestoreEnv) polled(copies ...externalpoints.ListedCopy) {
	e.t.Helper()
	for _, job := range e.jobs() {
		if done, _ := jobEnded(&job); done || !strings.HasPrefix(job.Name, "yoink-list-") {
			continue
		}
		var b bytes.Buffer
		if err := externalpoints.WriteReport(externalpoints.Listing{Copies: copies}, &b); err != nil {
			e.t.Fatal(err)
		}
		pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNamespace, Name: job.Name + "-x", Labels: map[string]string{"job-name": job.Name}}}
		if _, err := e.kube.CoreV1().Pods(listNamespace).Create(e.t.Context(), pod, metav1.CreateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		at := metav1.NewTime(e.now)
		job.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue, LastTransitionTime: at}}
		job.Status.CompletionTime = &at
		if _, err := e.kube.BatchV1().Jobs(listNamespace).UpdateStatus(e.t.Context(), &job, metav1.UpdateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		e.reports[job.Name] = b.String()
		return
	}
	e.t.Fatalf("no poll Job runs: %v", e.jobNames())
}

func (e *copyRestoreEnv) polls() int {
	n := 0
	for _, job := range e.jobs() {
		if strings.HasPrefix(job.Name, "yoink-list-") {
			n++
		}
	}
	return n
}

// While a copy is not dealt with, the policy's listing watches it every minute, independent of what the restore steps
// report: the time it shows the copy admitting addresses beyond the allowed ones is the exposure metric's, and once it
// is longer than the policy allows, the coordinator ends the restore, its running Job too, and releases the copy it
// took from the listing, also a beside's.
func TestTheListingWatchesAnOpenCopyAndReleasesOneExposedTooLong(t *testing.T) {
	for _, mode := range []string{api.ModeDrill, api.ModeBeside} {
		t.Run(mode, func(t *testing.T) {
			e := newCopyRestoreEnv(t, mode, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
			e.restricts()
			e.move()
			e.listed()
			if st := e.move(); stepState(st, "restore") != api.Running {
				t.Fatalf("the restore: %+v", st.Steps)
			}
			// the poll of 12:00 is due; the copy is ready with an access list open to every address
			e.pass()
			e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
			e.pass()
			if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != stamp(e.now) || open[0].ObservedID != "copy-1" {
				t.Fatalf("the observation: %+v", open)
			}
			// the stretch's start is a timestamp, which an alert ages by itself between passes
			since := fmt.Sprintf(`yoink_external_copy_exposed_since_timestamp_seconds{dataset="shop/orders-snapshots"} %d`, e.now.Unix())
			if !strings.Contains(e.series(), since) {
				t.Fatalf("no start of the stretch:\n%s", e.series())
			}
			// half a minute later the next poll is due, not a quarter of an hour later
			before := e.polls()
			e.now = e.now.Add(30 * time.Second)
			e.pass()
			if e.polls() != before+1 {
				t.Fatalf("%d polls half a minute later, was %d", e.polls(), before)
			}
			e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
			e.now = e.now.Add(30 * time.Second)
			e.pass()
			if !strings.Contains(e.series(), `yoink_external_copy_exposed_seconds{dataset="shop/orders-snapshots"} 60`) || !strings.Contains(e.series(), since) {
				t.Fatalf("a minute into the stretch:\n%s", e.series())
			}
			// within the policy's minute nothing ends the restore
			if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
				t.Fatalf("a copy exposed for a minute: %+v %+v", st.Steps, st.External)
			}
			e.now = e.now.Add(30 * time.Second)
			st := e.move()
			x := st.External
			if x.ExposedRelease == "" || stepState(st, "restore") != api.Failed || st.Conditions[0].Reason != "TargetNotIsolated" || !strings.Contains(st.cause(), "admitting addresses beyond the allowed ones") ||
				x.Copy == nil || x.Copy.ID != "copy-1" || stepState(st, "release") != api.Running {
				t.Fatalf("a copy exposed for 90 seconds: %q %+v %+v", st.cause(), st.Steps, x)
			}
			names := strings.Join(e.jobNames(), " ")
			if strings.Contains(names, shortName(restoreUID, "x-restore")) || !strings.Contains(names, shortName(restoreUID, "x-release-1")) {
				t.Fatalf("Jobs: %s", names)
			}
			if release := plans(t, e.job("release-1")); release[0].CopyID != "copy-1" {
				t.Fatalf("the release: %+v", release)
			}
			e.end("release-1", true, "")
			if st = e.move(); st.Phase != api.Failed || st.External.Released == "" || st.External.ExposedSeconds == nil || *st.External.ExposedSeconds != 90 {
				t.Fatalf("the end: %s %+v", st.Phase, st.External)
			}
		})
	}
}

// A copy the listing shows restricted to the allowed addresses, or private, is not exposed: no stretch starts, and an
// open one ends with the time it lasted.
func TestTheListingSeesARestrictedCopyAsNotExposed(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
	e.restricts()
	e.move()
	e.listed()
	e.move()
	e.pass()
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
	e.pass()
	e.now = e.now.Add(time.Minute)
	e.pass()
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true})
	e.pass()
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != "" || open[0].ObservedExposedSeconds != 60 {
		t.Fatalf("the observation: %+v", open)
	}
	e.now = e.now.Add(5 * time.Minute)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("a restricted copy: %+v %+v", st.Steps, st.External)
	}
}

// pollFailed ends the policy's own poll Job that runs as a failed one, without a listing.
func (e *copyRestoreEnv) pollFailed() {
	e.t.Helper()
	for _, job := range e.jobs() {
		if done, _ := jobEnded(&job); done || !strings.HasPrefix(job.Name, "yoink-list-") {
			continue
		}
		at := metav1.NewTime(e.now)
		job.Status.Conditions = []batch.JobCondition{{Type: batch.JobFailed, Status: core.ConditionTrue, LastTransitionTime: at, Reason: "BackoffLimitExceeded"}}
		if _, err := e.kube.BatchV1().Jobs(listNamespace).UpdateStatus(e.t.Context(), &job, metav1.UpdateOptions{}); err != nil {
			e.t.Fatal(err)
		}
		return
	}
	e.t.Fatalf("no poll Job runs: %v", e.jobNames())
}

// watchedOpen moves a Restore to its running restore Job while the policy's listing has recorded its copy admitting
// every address, and starts the next poll half a minute later: the stretch opened at the time it returns.
func (e *copyRestoreEnv) watchedOpen() time.Time {
	e.t.Helper()
	e.restricts()
	e.move()
	e.listed()
	if st := e.move(); stepState(st, "restore") != api.Running {
		e.t.Fatalf("the restore: %+v", st.Steps)
	}
	e.pass()
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
	e.pass()
	opened := e.now
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != stamp(opened) {
		e.t.Fatalf("the observation: %+v", open)
	}
	e.now = e.now.Add(30 * time.Second)
	e.pass()
	return opened
}

// A listing that ended before the coordinator judges a copy's exposure is what the judgement reads, also when the
// coordinator has not recorded it yet: a copy that listing shows restricted is not ended, and its stretch lasted until
// that listing ended.
func TestAListingThatEndedIsRecordedBeforeTheExposureIsJudged(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
	opened := e.watchedOpen()
	e.now = opened.Add(41 * time.Second)
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true})
	// the Restore's pass comes first, before the lister's has recorded the listing
	e.now = opened.Add(63 * time.Second)
	if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
		t.Fatalf("a copy a finished listing shows restricted: %+v %+v", st.Steps, st.External)
	}
	if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != "" || open[0].ObservedExposedSeconds != 41 {
		t.Fatalf("the observation: %+v", open)
	}
}

// A poll that runs past the next slot holds that slot's poll back only until it ends: the pass its end wakes starts
// the poll that is due at once, not at the slot after.
func TestAPollThatRanPastItsSlotIsFollowedAtOnce(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
	opened := e.watchedOpen()
	before := e.polls()
	e.now = opened.Add(41 * time.Second)
	e.pass()
	if e.polls() != before {
		t.Fatalf("%d polls while one runs, was %d", e.polls(), before)
	}
	e.now = opened.Add(65 * time.Second)
	e.pass()
	if e.polls() != before {
		t.Fatalf("%d polls while one runs past its slot, was %d", e.polls(), before)
	}
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true})
	e.pass()
	if e.polls() != before+1 {
		t.Fatalf("%d polls once the running one ended, was %d", e.polls(), before)
	}
}

// A listing that ended showing the copy still admitting more than the allowed addresses, or one that ended without a
// listing, leaves the stretch open: the coordinator ends the restore once it is longer than the policy allows.
func TestAListingThatEndedOpenOrWithoutAListingEndsTheRestoreAfterAMinute(t *testing.T) {
	for name, end := range map[string]func(e *copyRestoreEnv){
		"open": func(e *copyRestoreEnv) {
			e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
		},
		"no listing": func(e *copyRestoreEnv) { e.pollFailed() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
			opened := e.watchedOpen()
			e.now = opened.Add(41 * time.Second)
			end(e)
			e.now = opened.Add(59 * time.Second)
			if st := e.move(); stepState(st, "restore") != api.Running || st.External.ExposedRelease != "" {
				t.Fatalf("within the minute: %+v %+v", st.Steps, st.External)
			}
			e.now = opened.Add(61 * time.Second)
			if st := e.move(); st.External.ExposedRelease == "" || stepState(st, "restore") != api.Failed || st.Conditions[0].Reason != "TargetNotIsolated" {
				t.Fatalf("past the minute: %+v %+v", st.Steps, st.External)
			}
		})
	}
}

// A copy the steps and the listing both saw admitting more than the allowed addresses is recorded with the time
// either saw it so, counted once: the listing's stretch adds only what lies after the steps' last stretch ended.
func TestAnExposureTheStepsAndTheListingBothSawCountsOnce(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
	opened := e.watchedOpen()
	// the steps saw the copy open from 10 seconds before the listing did until 27 seconds after, then restricted
	e.now = opened.Add(27 * time.Second)
	restricted := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true, Created: opened.Add(-time.Minute),
		ExposedSeconds: 37, ExposedUntil: e.now, Outputs: map[string]string{"host": "203.0.113.7"}}
	e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &restricted}))
	e.move()
	// the listing still shows it open past the minute
	e.now = opened.Add(41 * time.Second)
	e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
	e.now = opened.Add(61 * time.Second)
	if st := e.move(); st.External.ExposedRelease == "" || stepState(st, "release") != api.Running {
		t.Fatalf("past the minute: %+v %+v", st.Steps, st.External)
	}
	e.now = opened.Add(90 * time.Second)
	e.end("release-1", true, "")
	if x := e.move().External; x.Released == "" || x.ExposedSeconds == nil || *x.ExposedSeconds != 37+63 {
		t.Fatalf("the record: %+v", x)
	}
}

// A copy whose release has started is never ended for exposure: its maker shows no access list for a copy it is
// deleting, so a listing during the release counts the copy exposed until it is gone, and ending the restore would
// start the release that already runs. Whether the release still runs or has ended when the coordinator next judges
// the copy, the restore keeps its verdict (stg, 2026-12-09: a verified restore test failed TargetNotIsolated a minute
// after a listing caught its copy being deleted).
func TestACopyWhoseReleaseStartedIsNotEndedForExposure(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("release ended %v", ended), func(t *testing.T) {
			e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
			e.restricts()
			e.move()
			e.listed()
			e.move()
			restricted := externalpoints.Copy{ID: "copy-1", Name: restoreCopy, Public: true, Restricted: true, Created: e.now.Add(-time.Minute),
				ExposedSeconds: 37, ExposedUntil: e.now, Outputs: map[string]string{"host": "203.0.113.7"}}
			e.end("restore", true, runReport(t, externalpoints.RunReport{Copy: &restricted}))
			e.move()
			e.end("verify", true, "")
			if st := e.move(); stepState(st, "release") != api.Running {
				t.Fatalf("the release: %+v", st.Steps)
			}
			// a listing while the maker deletes the copy shows it public without its access list
			e.pass()
			e.polled(externalpoints.ListedCopy{ID: "copy-1", Name: restoreCopy, Public: true})
			e.pass()
			opened := e.now
			if open := e.openCopies(); len(open) != 1 || open[0].ObservedExposedSince != stamp(opened) {
				t.Fatalf("the observation: %+v", open)
			}
			if ended {
				e.now = opened.Add(4 * time.Second)
				e.end("release-1", true, "")
			}
			e.now = opened.Add(61 * time.Second)
			st := e.move()
			if st.External.ExposedRelease != "" || stepState(st, "verify") != api.Succeeded {
				t.Fatalf("a copy under release, judged past the minute: %q %+v %+v", st.cause(), st.Steps, st.External)
			}
			if !ended {
				if stepState(st, "release") != api.Running || st.Phase != api.Running {
					t.Fatalf("the running release: %s %+v", st.Phase, st.Steps)
				}
				e.end("release-1", true, "")
				st = e.move()
			}
			if st.Phase != api.Succeeded || st.Conditions[0].Reason != "Verified" || st.External.Released == "" {
				t.Fatalf("the outcome: %s %q %+v", st.Phase, st.cause(), st.External)
			}
		})
	}
}

// listsCopyACLs lets the fake provider's list action show the copies restores made and, with a step for each listed
// copy, each one's access list.
func listsCopyACLs(spec map[string]any) {
	listsCopies(spec)
	actions := spec["actions"].(map[string]any)
	actions["list"] = append(actions["list"].([]any), map[string]any{
		"forEach": map[string]any{"from": "instances.json", "as": "copy", "key": "id", "where": map[string]any{"path": "name", "prefix": "yoink-copy-"}},
		"exec":    []any{"cli", "acl", "list", "instance-id=$(each.copy.id)", "project=$(source.project)"}, "stdout": map[string]any{"file": "/work/acls.json"}})
	spec["externalPoints"].(map[string]any)["copies"].(map[string]any)["restricted"] = map[string]any{"from": "acls.json", "address": "ip"}
}

// A list step for each item reads the item's fields as $(each.<as>.<path>) beside the policy's source; it names no
// other item, and the policy's allowed addresses reach the report, which judges each copy's access list.
func TestAListStepForEachItemReadsTheItemsFields(t *testing.T) {
	e := newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) { restrictedProcedure(spec); listsCopyACLs(spec) })
	e.restricts()
	e.move()
	list := e.job("list")
	steps := list.Spec.Template.Spec.InitContainers
	var plan externalpoints.StepPlan
	if err := json.Unmarshal([]byte(steps[len(steps)-1].Env[0].Value), &plan); err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Exec, " ") != "cli acl list instance-id=$(each.copy.id) project=project-1" || plan.ForEach == nil || plan.ForEach.Key != "id" || plan.ForEach.Where.Prefix != "yoink-copy-" {
		t.Fatalf("the step for each copy: %+v", plan)
	}
	if report := list.Spec.Template.Spec.Containers[0].Env[0].Value; !strings.Contains(report, `"allowedAddresses":["192.0.2.0/24","2001:db8:1::/56"]`) || !strings.Contains(report, `"restricted":{"from":"acls.json"`) {
		t.Fatalf("the report's mapping: %s", report)
	}
	// another item's fields are none of the step's
	e = newCopyRestoreEnv(t, api.ModeDrill, func(spec map[string]any) {
		listsCopyACLs(spec)
		list := spec["actions"].(map[string]any)["list"].([]any)
		list[len(list)-1].(map[string]any)["exec"] = []any{"cli", "acl", "list", "instance-id=$(each.other.id)"}
	})
	if st := e.move(); !strings.Contains(st.cause(), "$(each.other.id)") {
		t.Fatalf("a step naming another item: %q", st.cause())
	}
}
