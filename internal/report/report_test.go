package report

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/retention"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

var now = time.Date(2030, 3, 10, 12, 0, 0, 0, time.UTC)

var errDenied = errors.New("forbidden")

func ago(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(-d)); return &t }

func seconds(n int64) *int64 { return &n }

var subject = statusview.ResourceRef{APIVersion: "example.org/v1", Kind: "Widget", Name: "orders"}

func point(age time.Duration, sites ...string) archive.RecoveryPoint {
	at := now.Add(-age)
	p := archive.RecoveryPoint{Spec: archive.RecoveryPointSpec{
		DataSet:      archive.PointDataSet{Name: "orders", Exists: true},
		Registration: &archive.PointRegistration{Subject: archive.PointSubject{APIVersion: subject.APIVersion, Kind: subject.Kind, Name: subject.Name}},
		ID:           "sha256:" + at.Format("150405"),
		Run:          at.Format("20060102T150405Z"),
		Started:      ago(age), Tier: "gold",
	}}
	p.Namespace = "shop"
	for _, site := range sites {
		locked := metav1.NewTime(at.AddDate(0, 0, 30))
		p.Spec.Copies = append(p.Spec.Copies, archive.PointCopy{Site: site, State: repository.CopyVisible, LockedUntil: &locked})
	}
	return p
}

// good is a cluster in which every control of its one data set holds; each test breaks one fact of it.
func good() Facts {
	every := true
	clean := api.Finding{Wrong: map[string]int64{"shorter": 0, "longer": 0, "mode": 0, "legal_hold": 0}}
	return Facts{
		Cluster: "lab",
		DataSets: []statusview.DataSet{{
			Namespace: "shop", Name: "orders", Tier: "gold", Created: *ago(90 * 24 * time.Hour),
			Binding: &statusview.ProcedureBinding{Subject: subject, State: "Registered"},
			Finished: []statusview.FinishedRestore{{
				Restore: "orders-test-1", Mode: "drill", Phase: "Succeeded", Class: "Verified", Point: "sha256:abc", Tier: "gold",
				Finished: ago(2 * 24 * time.Hour), Seconds: seconds(300), DataAgeSeconds: seconds(3600),
			}},
		}},
		Declared: Declarations{
			Tiers: map[string]statusview.Tier{"gold": {CaptureEvery: 6 * time.Hour, PlanRef: "two", RetentionRef: "month",
				RestoreTests: []statusview.TierTest{{Every: 7 * 24 * time.Hour}}}},
			Plans: map[string]placement.DeclaredPlan{"two": {RequiredDomains: 2, Copies: []placement.DeclaredCopy{
				{Name: "near", Site: "a", Mode: "COMPLIANCE", Days: 30},
				{Name: "far", Site: "b", Hops: 1, Mode: "COMPLIANCE", Days: 30},
			}}},
			Domains: map[string]string{"a": "zone-a", "b": "zone-b"},
			Strategies: map[string]retention.Strategy{"month": {Engine: "calendar/v1", Windows: []retention.Window{
				{Select: retention.Selector{Every: &every}, KeepFor: "14d", Copies: []string{"near", "far"}}}}},
		},
		Points:   []archive.RecoveryPoint{point(time.Hour, "a", "b"), point(7*time.Hour, "a", "b")},
		Findings: api.Findings{Polled: now.Add(-time.Minute), DataSets: map[string]map[string]api.Finding{"shop/orders": {"a": clean, "b": clean}}},
	}
}

func control(t *testing.T, f Facts, id string) Control {
	t.Helper()
	r := Evaluate(f, now, "test")
	if len(r.DataSets) != 1 {
		t.Fatalf("data sets: %+v", r.DataSets)
	}
	for _, c := range r.DataSets[0].Controls {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no control %s", id)
	return Control{}
}

func TestEveryControlHoldsOfACompleteCluster(t *testing.T) {
	r := Evaluate(good(), now, "1.2.3")
	for _, c := range r.DataSets[0].Controls {
		if c.Status != Compliant {
			t.Errorf("%s: %s (%s)", c.ID, c.Status, c.Reason)
		}
	}
	if len(r.DataSets[0].Controls) != 5 || r.DataSets[0].Status != Compliant || r.ExitCode() != 0 {
		t.Fatalf("%+v", r)
	}
	if r.SchemaVersion != "yoink.report/v1" || r.Program != "1.2.3" || r.Cluster != "lab" || !r.GeneratedAt.Equal(now) {
		t.Fatalf("%+v", r)
	}
}

type breach struct {
	name string
	brk  func(*Facts)
	want Status
}

func check(t *testing.T, id string, cases []breach) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := good()
			c.brk(&f)
			got := control(t, f, id)
			if got.Status != c.want || got.Reason == "" {
				t.Errorf("%s: %s (%q), want %s", id, got.Status, got.Reason, c.want)
			}
			if code := Evaluate(f, now, "test").ExitCode(); code == 0 {
				t.Error("exit code 0 for a control that does not hold")
			}
		})
	}
}

func TestRegisteredUnderTier(t *testing.T) {
	check(t, ControlRegistered, []breach{
		{"refused", func(f *Facts) { f.DataSets[0].Binding.State, f.DataSets[0].Tier = "Refused", "" }, NonCompliant},
		{"registered without a tier", func(f *Facts) { f.DataSets[0].Tier = "" }, NonCompliant},
		{"tier does not exist", func(f *Facts) { f.DataSets[0].Tier = "bronze" }, NonCompliant},
		{"no decision for this generation", func(f *Facts) { f.DataSets[0].Binding.State, f.DataSets[0].Tier = "Pending", "" }, Insufficient},
		{"tiers unreadable", func(f *Facts) { f.Declared.Tiers, f.Declared.TiersErr = nil, errDenied }, Insufficient},
	})
}

func TestNewestPointAge(t *testing.T) {
	old := func(f *Facts) { f.Points = []archive.RecoveryPoint{point(8*time.Hour, "a", "b")} }
	check(t, ControlFreshness, []breach{
		{"too old", old, NonCompliant},
		{"no point at all", func(f *Facts) { f.Points = nil }, NonCompliant},
		{"only incomplete copies", func(f *Facts) {
			f.Points = []archive.RecoveryPoint{point(time.Hour, "a")}
			f.Points[0].Spec.Copies[0].State = repository.CopyMissingParts
		}, NonCompliant},
		{"points of another subject only", func(f *Facts) {
			for i := range f.Points {
				f.Points[i].Spec.Registration.Subject.Name = "other"
			}
		}, NonCompliant},
		{"newer point unverified", func(f *Facts) {
			old(f)
			p := point(time.Hour, "a")
			p.Spec.Copies[0].State = repository.CopyUnverified
			f.Points = append(f.Points, p)
		}, Insufficient},
		{"newer point unregistered", func(f *Facts) {
			old(f)
			p := point(time.Hour, "a")
			p.Spec.Registration = nil
			f.Points = append(f.Points, p)
		}, Insufficient},
		{"first backup not due", func(f *Facts) { f.Points, f.DataSets[0].Created = nil, *ago(time.Hour) }, Insufficient},
		{"points unreadable", func(f *Facts) { f.Points, f.PointsErr = nil, errDenied }, Insufficient},
		{"point from the future", func(f *Facts) { f.Points = []archive.RecoveryPoint{point(-time.Hour, "a", "b")} }, Insufficient},
		{"no tier", func(f *Facts) { f.DataSets[0].Tier = "" }, Insufficient},
		{"tiers unreadable", func(f *Facts) { f.Declared.Tiers, f.Declared.TiersErr = nil, errDenied }, Insufficient},
	})
}

func TestRetentionAndLocks(t *testing.T) {
	finding := func(f *Facts, site string, change func(*api.Finding)) {
		v := f.Findings.DataSets["shop/orders"][site]
		change(&v)
		f.Findings.DataSets["shop/orders"][site] = v
	}
	check(t, ControlRetention, []breach{
		{"lock ends before the window", func(f *Facts) { f.Points[1].Spec.Copies[1].LockedUntil = ago(0) }, NonCompliant},
		{"window longer than the store locks", func(f *Facts) { f.Declared.Plans["two"].Copies[0].Days = 7 }, NonCompliant},
		{"store not in compliance mode", func(f *Facts) { f.Declared.Plans["two"].Copies[0].Mode = "GOVERNANCE" }, NonCompliant},
		{"copy missing past its copy time", func(f *Facts) { f.Points = append(f.Points, point(24*time.Hour, "a")) }, NonCompliant},
		{"copy with missing parts", func(f *Facts) {
			f.Points = append(f.Points, point(24*time.Hour, "a", "b"))
			f.Points[2].Spec.Copies[1].State = repository.CopyMissingParts
		}, NonCompliant},
		{"wrong object lock", func(f *Facts) {
			finding(f, "b", func(v *api.Finding) {
				v.Wrong = map[string]int64{"shorter": 1, "longer": 0, "mode": 0, "legal_hold": 0}
			})
		}, NonCompliant},
		{"lock of a manifest unread", func(f *Facts) { f.Points[1].Spec.Copies[1].LockedUntil = nil }, Insufficient},
		{"copy unverified", func(f *Facts) { f.Points[1].Spec.Copies[1].State = repository.CopyUnverified }, Insufficient},
		{"no copy of a site verified yet", func(f *Facts) { f.Points = []archive.RecoveryPoint{point(time.Hour, "a")} }, Insufficient},
		{"no point", func(f *Facts) { f.Points = nil }, Insufficient},
		{"points unreadable", func(f *Facts) { f.PointsErr = errDenied }, Insufficient},
		{"unregistered point", func(f *Facts) { f.Points[1].Spec.Registration = nil }, Insufficient},
		{"tier of a point gone", func(f *Facts) { f.Points[1].Spec.Tier = "bronze" }, Insufficient},
		{"plan missing", func(f *Facts) { f.Declared.Plans = nil }, Insufficient},
		{"plans unreadable", func(f *Facts) { f.Declared.Plans, f.Declared.PlansErr = nil, errDenied }, Insufficient},
		{"stores unreadable", func(f *Facts) {
			f.Declared.StoresErr = errDenied
			for i := range f.Declared.Plans["two"].Copies {
				f.Declared.Plans["two"].Copies[i].Mode, f.Declared.Plans["two"].Copies[i].Days = "", 0
			}
		}, Insufficient},
		{"strategy unreadable", func(f *Facts) { f.Declared.Strategies, f.Declared.StrategiesErr = nil, errDenied }, Insufficient},
		{"findings unreadable", func(f *Facts) { f.Findings, f.FindingsErr = api.Findings{}, errDenied }, Insufficient},
		{"findings stale", func(f *Facts) { f.Findings.Polled = now.Add(-2 * time.Hour) }, Insufficient},
		{"findings never polled", func(f *Facts) { f.Findings.Polled = time.Time{} }, Insufficient},
		{"site not listed", func(f *Facts) { f.Findings.Unlisted = []string{"b"} }, Insufficient},
		{"site without a finding", func(f *Facts) { delete(f.Findings.DataSets["shop/orders"], "b") }, Insufficient},
		{"finding without lock counts", func(f *Facts) { finding(f, "b", func(v *api.Finding) { v.Wrong = nil }) }, Insufficient},
		{"finding with a kind left out", func(f *Facts) { finding(f, "b", func(v *api.Finding) { v.Wrong = map[string]int64{"shorter": 0} }) }, Insufficient},
		{"locks unread", func(f *Facts) { finding(f, "b", func(v *api.Finding) { v.Unread = 1 }) }, Insufficient},
	})
}

func TestIndependentCopies(t *testing.T) {
	old := func(sites ...string) func(*Facts) {
		return func(f *Facts) { f.Points = []archive.RecoveryPoint{point(5*time.Hour, sites...)} }
	}
	check(t, ControlCopies, []breach{
		{"one domain", old("a"), NonCompliant},
		{"both sites in one domain", func(f *Facts) { f.Declared.Domains["b"] = "zone-a" }, NonCompliant},
		{"copy with missing parts", func(f *Facts) {
			old("a", "b")(f)
			f.Points[0].Spec.Copies[1].State = repository.CopyMissingParts
		}, NonCompliant},
		{"copy unverified", func(f *Facts) {
			old("a", "b")(f)
			f.Points[0].Spec.Copies[1].State = repository.CopyUnverified
		}, Insufficient},
		{"only a point still being copied", func(f *Facts) { f.Points = []archive.RecoveryPoint{point(time.Minute, "a")} }, Insufficient},
		{"newer point unregistered", func(f *Facts) {
			f.Points = []archive.RecoveryPoint{point(5*time.Hour, "a"), point(6*time.Hour, "a", "b")}
			f.Points[0].Spec.Registration = nil
		}, Insufficient},
		{"site without a known domain", func(f *Facts) { delete(f.Declared.Domains, "b"); old("a", "b")(f) }, Insufficient},
		{"no point", func(f *Facts) { f.Points = nil }, Insufficient},
		{"points unreadable", func(f *Facts) { f.PointsErr = errDenied }, Insufficient},
		{"plans unreadable", func(f *Facts) { f.Declared.Plans, f.Declared.PlansErr = nil, errDenied }, Insufficient},
		{"sites unreadable", func(f *Facts) { f.Declared.Domains, f.Declared.SitesErr = nil, errDenied }, Insufficient},
		{"plan requires nothing", func(f *Facts) { p := f.Declared.Plans["two"]; p.RequiredDomains = 0; f.Declared.Plans["two"] = p }, Insufficient},
	})
}

func TestACopyStillBeingMadeIsJudgedOnTheOlderPoint(t *testing.T) {
	f := good()
	f.Points = []archive.RecoveryPoint{point(time.Minute, "a"), point(6*time.Hour, "a", "b")}
	c := control(t, f, ControlCopies)
	if c.Status != Compliant || c.Evidence.Point == nil || c.Evidence.Point.ID != f.Points[1].Spec.ID {
		t.Fatalf("%+v", c)
	}
}

func TestRestoreTest(t *testing.T) {
	last := func(change func(*statusview.FinishedRestore)) func(*Facts) {
		return func(f *Facts) { change(&f.DataSets[0].Finished[0]) }
	}
	retained := func(status metav1.ConditionStatus, reason string, created time.Duration) statusview.Restore {
		return statusview.Restore{Namespace: "shop", Name: "orders-test-2", DataSet: "orders", Mode: "drill", Created: *ago(created),
			Outcome: statusview.Condition{Status: status, Reason: reason}}
	}
	check(t, ControlRestoreTest, []breach{
		{"failed", last(func(r *statusview.FinishedRestore) { r.Phase, r.Class = "Failed", "PlatformError" }), NonCompliant},
		{"too old", last(func(r *statusview.FinishedRestore) { r.Finished = ago(30 * 24 * time.Hour) }), NonCompliant},
		{"restored nothing", last(func(r *statusview.FinishedRestore) { r.Class = "RestoredNothing" }), NonCompliant},
		{"failed test not yet in the records", func(f *Facts) { f.Restores = []statusview.Restore{retained("False", "VerifyFailed", time.Hour)} }, NonCompliant},
		{"newer test restored nothing, not yet in the records", func(f *Facts) { f.Restores = []statusview.Restore{retained("True", "RestoredNothing", time.Hour)} }, NonCompliant},
		{"outcome not recorded", last(func(r *statusview.FinishedRestore) { r.Class = "" }), Insufficient},
		{"outcome unknown", last(func(r *statusview.FinishedRestore) { r.Class = "Something" }), Insufficient},
		{"no finish time", last(func(r *statusview.FinishedRestore) { r.Finished = nil }), Insufficient},
		{"finished in the future", last(func(r *statusview.FinishedRestore) { r.Finished = ago(-time.Hour) }), Insufficient},
		{"never tested and overdue", func(f *Facts) { f.DataSets[0].Finished = nil }, NonCompliant},
		{"only a replacement check, overdue", last(func(r *statusview.FinishedRestore) { r.Check = "replacement" }), NonCompliant},
		{"only a restore beside, overdue", last(func(r *statusview.FinishedRestore) { r.Mode = "beside" }), NonCompliant},
		{"never tested, the first not due", func(f *Facts) { f.DataSets[0].Finished, f.DataSets[0].Created = nil, *ago(24 * time.Hour) }, Insufficient},
		{"never tested, age unknown", func(f *Facts) { f.DataSets[0].Finished, f.DataSets[0].Created = nil, metav1.Time{} }, Insufficient},
		{"a passed test the records do not show", func(f *Facts) {
			f.DataSets[0].Finished, f.Restores = nil, []statusview.Restore{retained("True", "Verified", time.Hour)}
		}, Insufficient},
		{"only stopped", last(func(r *statusview.FinishedRestore) { r.Phase = "Stopped" }), Insufficient},
		{"tier declares no test", func(f *Facts) { g := f.Declared.Tiers["gold"]; g.RestoreTests = nil; f.Declared.Tiers["gold"] = g }, Insufficient},
		{"tiers unreadable", func(f *Facts) { f.Declared.Tiers, f.Declared.TiersErr = nil, errDenied }, Insufficient},
	})
}

func TestRestoreTestEvidence(t *testing.T) {
	e := control(t, good(), ControlRestoreTest).Evidence.RestoreTest
	if e == nil || e.Restore != "orders-test-1" || e.Point != "sha256:abc" || *e.Seconds != 300 || *e.DataAgeSeconds != 3600 ||
		e.Finished == nil || !strings.HasPrefix(e.Record, "ConfigMap yoink-restores-") || !strings.Contains(e.TargetRemoved, "removed") {
		t.Fatalf("%+v", e)
	}
}

func TestAnOutcomeARetainedRestoreShowsVerified(t *testing.T) {
	f := good()
	f.DataSets[0].Finished[0].Class = ""
	f.Restores = []statusview.Restore{{Namespace: "shop", Name: "orders-test-1", DataSet: "orders", Mode: "drill", Created: *ago(49 * time.Hour),
		Outcome: statusview.Condition{Status: "True", Reason: "Verified"}}}
	if c := control(t, f, ControlRestoreTest); c.Status != Compliant {
		t.Fatalf("%+v", c)
	}
}

func TestExitCodesAndExternalDataSets(t *testing.T) {
	f := good()
	f.DataSets = append(f.DataSets, statusview.DataSet{Namespace: "shop", Name: "bucket", External: true, Binding: &statusview.ProcedureBinding{}})
	r := Evaluate(f, now, "test")
	if len(r.DataSets) != 1 || len(r.NotAssessed) != 1 || r.NotAssessed[0].Reason == "" || r.ExitCode() != 0 || r.Summary.NotAssessed != 1 {
		t.Fatalf("%+v", r)
	}
	f.DataSets = f.DataSets[1:]
	if code := Evaluate(f, now, "test").ExitCode(); code != ExitInsufficient {
		t.Errorf("nothing assessed: exit %d", code)
	}
	f = good()
	f.Points[0].Spec.Copies[0].State, f.PointsErr = "", errDenied
	if code := Evaluate(f, now, "test").ExitCode(); code != ExitInsufficient {
		t.Errorf("unreadable points: exit %d", code)
	}
	f = good()
	f.DataSets[0].Finished[0].Phase = "Failed"
	f.PointsErr = errDenied
	if code := Evaluate(f, now, "test").ExitCode(); code != ExitNonCompliant {
		t.Errorf("a failure beside missing data: exit %d", code)
	}
}

func TestMarkdownAndJSON(t *testing.T) {
	f := good()
	f.DataSets[0].Finished[0].RequestedBy = "a|b\n# c"
	r := Evaluate(f, now, "1.2.3")
	md := r.Markdown()
	for _, want := range []string{"2030-03-10T12:00:00Z", "lab", "1.2.3", "shop/orders", "orders-test-1", "compliant", "all namespaces"} {
		if !strings.Contains(md, want) {
			t.Errorf("no %q in\n%s", want, md)
		}
	}
	if strings.Contains(md, "\n# c") {
		t.Errorf("a value of the cluster broke out of its line:\n%s", md)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"schemaVersion":"yoink.report/v1"`, `"generatedAt":"2030-03-10T12:00:00Z"`, `"status":"compliant"`, `"inventory":"registeredDataSets"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %s in %s", want, data)
		}
	}
}

func TestTheCopyBudgetIsTheReadersUnlessTheCallerSaysOne(t *testing.T) {
	// a point three hours old that has not reached site b, one write after capture
	young := func(f *Facts) {
		f.Points = []archive.RecoveryPoint{point(3*time.Hour, "a"), point(9*time.Hour, "a", "b")}
	}
	for _, c := range []struct {
		name           string
		reader, option time.Duration
		seconds        int64
		source         string
		want           Status
	}{
		{"neither said", 0, 0, 9000, "default", NonCompliant},
		{"the reader's", 4 * time.Hour, 0, 14400, "ageReader", Compliant},
		{"the option over the reader's", 4 * time.Hour, time.Hour, 3600, "option", NonCompliant},
	} {
		f := good()
		young(&f)
		f.Findings.CopyBudgetSeconds, f.CopyBudget = int(c.reader.Seconds()), c.option
		// retention: the copy that is not there yet
		got := control(t, f, ControlRetention)
		if got.Status != c.want || got.Evidence.CopyBudgetSeconds != c.seconds || got.Evidence.CopyBudgetSource != c.source {
			t.Errorf("%s: %s, budget %d from %q (%s)", c.name, got.Status, got.Evidence.CopyBudgetSeconds, got.Evidence.CopyBudgetSource, got.Reason)
		}
		if e := control(t, f, ControlCopies).Evidence; e.CopyBudgetSeconds != c.seconds || e.CopyBudgetSource != c.source {
			t.Errorf("%s: copies used %d from %q", c.name, e.CopyBudgetSeconds, e.CopyBudgetSource)
		}
	}
}

// The copier writes a point into no copy once it is past the days a store of the plan locks for: a copy a lifecycle
// rule removed first is no finding.
func TestACopyGoneOfAPointPastItsRetentionIsNoViolation(t *testing.T) {
	f := good()
	f.Points = []archive.RecoveryPoint{point(30*24*time.Hour, "a")}
	if c := control(t, f, ControlCopies); c.Status != Insufficient || !strings.Contains(c.Reason, "past") {
		t.Errorf("%s: %q", c.Status, c.Reason)
	}
	if c := control(t, f, ControlRetention); c.Status == NonCompliant {
		t.Errorf("%s: %q", c.Status, c.Reason)
	}
}
