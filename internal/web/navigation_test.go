package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

var fleetPlace = place{Fleet: true, Clusters: []string{"east", "west"}}

func TestTheMainMenuKeepsThePagesScope(t *testing.T) {
	for _, tc := range []struct {
		name               string
		here               place
		cluster, namespace string
		want               []string
	}{
		{"the fleet's lists", fleetPlace, "", "", []string{"/", "/datasets", "/runs", "/points", "/switchovers"}},
		{"a namespace of a cluster", fleetPlace, "east", "idp", []string{
			"/?cluster=east&namespace=idp", "/datasets?cluster=east&namespace=idp",
			"/runs?cluster=east&namespace=idp", "/points?cluster=east&namespace=idp", "/switchovers?cluster=east&namespace=idp"}},
		{"a single cluster's console", place{Clusters: []string{"east"}, Cluster: "east"}, "east", "", []string{"/", "/datasets", "/runs?cluster=east", "/points?cluster=east", "/switchovers?cluster=east"}},
	} {
		var got []string
		for _, link := range tc.here.frameOf("overview", tc.cluster, tc.namespace, nil, viewer{}).Links {
			got = append(got, link.Href)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestTheScopeBarOffersTheConsolesClusters(t *testing.T) {
	f := fleetPlace.frameOf("datasets", "east", "idp", []string{"gitlab"}, viewer{})
	if f.Action != "/datasets" || !f.ClusterField || len(f.Clusters) != 3 || !f.Clusters[1].Selected || f.NamespaceOff {
		t.Errorf("a cluster's data sets: %+v", f)
	}
	if !reflect.DeepEqual(f.Namespaces, []string{"gitlab", "idp"}) || !f.UnknownNamespace {
		t.Errorf("the namespace shown is missing from %q, or not reported", f.Namespaces)
	}
	if f.RightsHref != "/access?cluster=east&namespace=idp" {
		t.Errorf("rights: %q", f.RightsHref)
	}
	all := fleetPlace.frameOf("overview", "", "", []string{"gitlab"}, viewer{})
	if all.Action != "/" || !all.NamespaceOff || all.RightsHref != "" || !all.Clusters[0].Selected {
		t.Errorf("the fleet: %+v", all)
	}
	run := fleetPlace.frameOf("runs", "east", "idp", nil, viewer{})
	if run.Action != "/runs" || run.UnknownNamespace {
		t.Errorf("a run: %+v", run)
	}
	unknown := fleetPlace.frameOf("datasets", "nowhere", "", nil, viewer{})
	if !unknown.UnknownCluster || unknown.Clusters[3].Value != "nowhere" || !unknown.Clusters[3].Selected || unknown.RightsHref != "" {
		t.Errorf("a cluster the console does not have: %+v", unknown)
	}
	single := place{Clusters: []string{"east"}, Cluster: "east"}.frameOf("datasets", "east", "", nil, viewer{})
	if single.ClusterField || len(single.Clusters) != 1 || single.Action != "/datasets" || single.RightsHref != "/access" || single.NamespaceOff {
		t.Errorf("a single cluster: %+v", single)
	}
}

func TestBreadcrumbsLeadThroughTheSectionsListsToTheObject(t *testing.T) {
	for _, tc := range []struct {
		name               string
		here               place
		view               string
		cluster, namespace string
		trail              []crumb
		want               []crumb
	}{
		{"a run", fleetPlace, "runs", "east", "idp", []crumb{{"Run", "postgresql-backup-1", ""}}, []crumb{
			{"", "Runs", "/runs"}, {"Cluster", "east", "/runs?cluster=east"}, {"Namespace", "idp", "/runs?cluster=east&namespace=idp"}, {"Run", "postgresql-backup-1", ""}}},
		{"a data set's recovery points", fleetPlace, "datasets", "east", "shop", []crumb{{"Data set", "orders", "/datasets?cluster=east&namespace=shop#dataset-shop/orders"}, {"", "Recovery points", ""}}, []crumb{
			{"", "Data sets", "/datasets"}, {"Cluster", "east", "/datasets?cluster=east"}, {"Namespace", "shop", "/datasets?cluster=east&namespace=shop"},
			{"Data set", "orders", "/datasets?cluster=east&namespace=shop#dataset-shop/orders"}, {"", "Recovery points", ""}}},
		{"a single cluster's run", place{Clusters: []string{"east"}, Cluster: "east"}, "runs", "east", "", []crumb{{"Run", "orders-1", ""}}, []crumb{
			{"", "Runs", "/runs"}, {"Cluster", "east", "/runs?cluster=east"}, {"Run", "orders-1", ""}}},
	} {
		if got := tc.here.breadcrumbs(tc.view, tc.cluster, tc.namespace, tc.trail...); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A breadcrumb that names an object says its kind: a namespace and the data set in it may share a name, and the trail
// tells them apart.
func TestEachBreadcrumbNamesItsObjectsKind(t *testing.T) {
	point := archive.RecoveryPoint{Spec: archive.RecoveryPointSpec{Run: "20261202t210139z", DataSet: archive.PointDataSet{Name: "orders", Exists: true},
		Finished: &metav1.Time{Time: time.Date(2026, 12, 2, 21, 1, 39, 0, time.UTC)}}}
	point.Namespace = "orders"
	var out strings.Builder
	if err := pages(fleetPlace).ExecuteTemplate(&out, "point", pointPage{Point: pointView{RecoveryPoint: point, Place: fleetPlace, Cluster: "east"}}); err != nil {
		t.Fatal(err)
	}
	page := out.String()
	trail := page[strings.Index(page, `<nav class="breadcrumbs"`):]
	trail = trail[:strings.Index(trail, "</nav>")]
	for _, want := range []string{
		`<li><a href="/points">Recovery points</a></li>`,
		`<li><span class="crumb-kind">Cluster</span> <a href="/points?cluster=east">east</a></li>`,
		`<li><span class="crumb-kind">Namespace</span> <a href="/points?cluster=east&amp;namespace=orders">orders</a></li>`,
		`<li><span class="crumb-kind">Data set</span> <a href="/clusters/east/namespaces/orders/datasets/orders">orders</a></li>`,
		`<li><span class="crumb-kind">Recovery point</span> <span aria-current="page">2 Dec 2026 21:01 UTC</span></li>`,
	} {
		if !strings.Contains(trail, want) {
			t.Errorf("the trail lacks %s:\n%s", want, trail)
		}
	}
	// the heading's line and the title say what each name is, too
	for _, want := range []string{`<p class="sub">Recovery point of data set orders · namespace orders · cluster east</p>`, "<title>Point of 2 Dec 2026 21:01 UTC · data set orders · Yoink!</title>"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}

func TestAPagesStreamStartsWhereItWasRead(t *testing.T) {
	s := Status{Cluster: "east", DataSetVersion: "12", RestoreVersion: "7"}
	if got := fleetPlace.streamHref("east", "idp", &s, nil); got != "/events?cluster=east&events=DataSet&namespace=idp&since=east.datasets.12&since=east.restores.7" {
		t.Errorf("got %q", got)
	}
	if got := fleetPlace.streamHref("nowhere", ""); got != "" {
		t.Errorf("a cluster the console does not have has a stream: %q", got)
	}
	cursors, ok := liveCursors([]string{"east.datasets.12", "east.backups.3"})
	if !ok || cursors["east"]["datasets"] != "12" || cursors["east"]["backups"] != "3" {
		t.Errorf("cursors: %v", cursors)
	}
	for _, bad := range []string{"east.jobs.1", "east.datasets.", "east"} {
		if _, ok := liveCursors([]string{bad}); ok {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestAnEmptyNamespaceScopesToEveryNamespace(t *testing.T) {
	for raw, want := range map[string]struct {
		namespace string
		valid     bool
	}{
		"":                      {"", true},
		"namespace=":            {"", true},
		"namespace=shop":        {"shop", true},
		"namespace=..%2F":       {"", false},
		"namespace=a&namespace": {"", false},
	} {
		query, err := url.ParseQuery(raw)
		if err != nil {
			t.Fatal(err)
		}
		namespace, valid := scopeNamespace(query)
		if valid != want.valid || (valid && namespace != want.namespace) {
			t.Errorf("%q: got %q, %v", raw, namespace, valid)
		}
	}
}

func TestAgesAreInTheConsolesWords(t *testing.T) {
	for d, want := range map[string]string{"45s": "45 s", "200s": "3 min 20 s", "24m": "24 min", "5h10m": "5 h 10 min", "56h": "2 d 8 h", "48h": "2 d"} {
		parsed, _ := time.ParseDuration(d)
		if got := duration(parsed); got != want {
			t.Errorf("%s: got %q, want %q", d, got, want)
		}
	}
}

func TestALogLineCannotForgeAnEventField(t *testing.T) {
	if got := logEvent("10%\r50%\r\nevent: access\rdone"); got != "event: log\ndata: 10%\ndata: 50%\ndata: event: access\ndata: done\n\n" {
		t.Errorf("got %q", got)
	}
}

func TestStartedByScheduleListsOnlyWhatTheScheduleStarted(t *testing.T) {
	f := runFilter{By: "schedule"}
	for by, want := range map[string]bool{"schedule": true, "rule": true, "person": false, "": false} {
		if got := f.matches(statusview.Run{Trigger: statusview.Trigger{By: by}}); got != want {
			t.Errorf("%q: got %v", by, got)
		}
	}
}

func TestLogFollowerHandlesAnUnsuccessfulConnection(t *testing.T) {
	const cursor = "2026-11-28T10:00:01Z"
	const line = "2026-11-28T10:00:02Z recovered"
	for _, tc := range []struct {
		status    int
		wantLines []string
	}{
		{http.StatusServiceUnavailable, []string{line}},
		{http.StatusTooManyRequests, []string{line}},
		{http.StatusForbidden, nil},
		{http.StatusNotFound, nil},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var calls atomic.Int32
			cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					http.Error(w, http.StatusText(tc.status), tc.status)
					return
				}
				if got := r.URL.Query().Get("sinceTime"); got != cursor {
					t.Errorf("retry sinceTime = %q, want %q", got, cursor)
				}
				_, _ = w.Write([]byte(cursor + " already shown\n" + line + "\n"))
			}))
			defer cluster.Close()
			core, err := kubernetes.NewForConfig(&rest.Config{Host: cluster.URL})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var got []string
			followLog(func(string) (kubernetes.Interface, error) { return core, nil })(ctx, "", "shop", "pod", "step", cursor, func(line string) {
				got = append(got, line)
				cancel()
			})
			if !reflect.DeepEqual(got, tc.wantLines) || ctx.Err() == context.DeadlineExceeded {
				t.Fatalf("received %q after %d requests, want %q", got, calls.Load(), tc.wantLines)
			}
		})
	}
}

func TestAFollowedLogCutsLongLinesAndKeepsGoing(t *testing.T) {
	long := "2026-11-28T10:00:02Z " + strings.Repeat("x", 70<<10)
	var sent []string
	last := relayLines(strings.NewReader("2026-11-28T10:00:01Z old\n"+long+"\n2026-11-28T10:00:03Z next\n"), "2026-11-28T10:00:01Z", func(line string) { sent = append(sent, line) })
	if len(sent) != 2 || len(sent[0]) != 64<<10 || sent[1] != "2026-11-28T10:00:03Z next" || last != "2026-11-28T10:00:03Z" {
		t.Errorf("sent %d lines, the first %d bytes, then %q; last %q", len(sent), len(sent[0]), sent[len(sent)-1], last)
	}
}

func TestFollowedLogKeepsAllNewLinesWithinOneSecond(t *testing.T) {
	const cursor = "2026-11-28T10:00:02Z"
	const first = "2026-11-28T10:00:02.1Z first"
	const second = "2026-11-28T10:00:02.1Z second"
	const third = "2026-11-28T10:00:02.100001Z third"
	input := cursor + " already shown\n" + first + "\n" + second + "\n" + third + "\n"
	var sent []string
	last := relayLines(strings.NewReader(input), cursor, func(line string) { sent = append(sent, line) })
	if strings.Join(sent, "\n") != strings.Join([]string{first, second, third}, "\n") || last != "2026-11-28T10:00:02.100001Z" {
		t.Fatalf("sent %q, last %q", sent, last)
	}
}

func TestALineTheStreamBreaksInIsLeftForTheNextFollow(t *testing.T) {
	var sent []string
	last := relayLines(strings.NewReader("2026-11-28T10:00:02Z whole\n2026-11-28T10:00:03Z cut sh"), "", func(line string) { sent = append(sent, line) })
	if len(sent) != 1 || last != "2026-11-28T10:00:02Z" {
		t.Errorf("sent %q, last %q", sent, last)
	}
}

func TestALogsTailKeepsItsNewestWholeLines(t *testing.T) {
	old := strings.Repeat("o", 70<<10)
	tail, err := logTail(strings.NewReader(old + "\n2026-11-28T10:00:00Z error: the end\n"))
	if err != nil || tail != "2026-11-28T10:00:00Z error: the end\n" {
		t.Errorf("got %q, %v", tail[:min(len(tail), 80)], err)
	}
}

func TestLogTailKeepsAWholeLineExactlyAtTheBoundary(t *testing.T) {
	const limit = 64 << 10
	want := "first complete line\n"
	want += strings.Repeat("x", limit-len(want)-1) + "\n"
	got, err := logTail(strings.NewReader("old\n" + want))
	if err != nil || got != want {
		t.Fatalf("got %d bytes, err=%v; want both complete lines", len(got), err)
	}
}

func TestLogTailShowsTheDiagnosticAtTheEndOfAnOversizedLine(t *testing.T) {
	const stamp = "2026-11-28T10:00:00.123456Z"
	for _, end := range []string{"", "\n"} {
		raw := "older line\n" + stamp + " " + strings.Repeat("x", 512<<10) + " connection failed" + end
		got, err := logTail(strings.NewReader(raw))
		if err != nil || len(got) > 64<<10 || !strings.HasPrefix(got, stamp+" ") || !strings.HasSuffix(got, " connection failed"+end) {
			t.Errorf("newline=%t: got %d bytes, err=%v; want the last line's timestamp and final diagnostic", end != "", len(got), err)
		}
	}
}

func TestLogTailKeepsTheDisplayBoundAfterUTF8Repair(t *testing.T) {
	const stamp = "2026-11-28T10:00:00Z"
	raw := stamp + " " + strings.Repeat("x\xff", 24<<10) + " diagnostic\n"
	got, err := logTail(strings.NewReader(raw))
	if err != nil || len(got) > 64<<10 || !strings.HasPrefix(got, stamp+" ") || !strings.HasSuffix(got, " diagnostic\n") {
		t.Fatalf("repaired log tail = %d bytes, err=%v", len(got), err)
	}
}

func TestLogTailDetectsAnIncompleteResponse(t *testing.T) {
	tail, err := logTail(strings.NewReader(strings.Repeat("x", 16<<20) + "\nlast line\n"))
	if err == nil || tail != "" {
		t.Fatalf("read limit hid the last line: returned %d bytes, err=%v", len(tail), err)
	}
}

func TestARunsPageFollowsTheEventsOfItsRunOnly(t *testing.T) {
	extra, ok := liveEvents(url.Values{"events": {"Backup/orders-1"}})
	if !ok || len(extra) != 1 || extra[0].field != "involvedObject.kind=Backup,involvedObject.name=orders-1" || extra[0].resource.Resource != "events" {
		t.Errorf("got %+v, %v", extra, ok)
	}
	for _, bad := range []string{"Pod/x", "Backup/", "Backup/a,involvedObject.name=b", "Backup"} {
		if _, ok := liveEvents(url.Values{"events": {bad}}); ok {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestHowOftenIsInPeoplesWords(t *testing.T) {
	for in, want := range map[string]string{"1h0m0s": "every hour", "4h0m0s": "every 4 hours", "30m": "every 30 minutes", "24h": "every day", "48h": "every 2 days", "90m": "every 90 minutes", "weekly": "weekly"} {
		if got := everyOf(in); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

// testdata/relative-times.json: the words a time shows, which live.js must show too (tests/browser/test_live.py).
func TestRelativeTimesChangeOnlyByTheMinute(t *testing.T) {
	raw, err := os.ReadFile("testdata/relative-times.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Now   time.Time `json:"now"`
		Cases [][2]any  `json:"cases"`
	}
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	for _, c := range vectors.Cases {
		before, want := time.Duration(c[0].(float64))*time.Second, c[1].(string)
		at := metav1.NewTime(vectors.Now.Add(-before))
		if got := age(&at, vectors.Now); got != want {
			t.Errorf("%v before now: got %q, want %q", before, got, want)
		}
	}
}

func BenchmarkLargePodLogTail(b *testing.B) {
	const line = "2026-11-28T10:00:00Z "
	input := strings.Repeat(line+strings.Repeat("x", 32<<10)+"\n", 300)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := logTail(strings.NewReader(input)); err != nil {
			b.Fatal(err)
		}
	}
}
