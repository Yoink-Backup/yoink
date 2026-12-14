package web_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/web"
)

// runningSwitchover is a run's record as the run writes it while precheck.third runs: written at updated, the step
// started 3 minutes before it and may take 30 minutes.
func runningSwitchover(name, recordedIn string, updated time.Time) string {
	at := func(d time.Duration) string { return updated.Add(d).UTC().Format(time.RFC3339) }
	return fmt.Sprintf(`{"metadata":{"name":%[1]q},"spec":{"runID":%[1]q,"mode":"fresh","plan":"drill","source":"cell-a","target":"cell",
	"runBy":"oidc:jonas","outcome":"Running","started":%[2]q,"phase":"precheck","step":"precheck.third","updated":%[3]q,"recordedIn":%[4]q,
	"phases":[{"name":"provision","state":"Succeeded","steps":[{"name":"first","type":"action","state":"Succeeded","attempts":1,
		"started":%[2]q,"ended":%[5]q,"timeout":"1h0m0s"}]},
	{"name":"precheck","state":"Running","steps":[{"name":"third","type":"action","action":"wait-ready","state":"Running","attempts":1,
		"started":%[6]q,"timeout":"30m0s"}]}]}}`, name, at(-20*time.Minute), at(0), recordedIn, at(-18*time.Minute), at(-3*time.Minute))
}

// liveSwitchoverAPI serves one switchover record to the viewer.
func liveSwitchoverAPI(t *testing.T, record string) http.HandlerFunc {
	prefix := "/apis/" + api.Group + "/" + api.Version + "/switchovers"
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case prefix:
			list(w, "Switchover", record, "")
		case prefix + "/sw-live":
			object(w, "Switchover", record)
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			notFound(w)
		}
	}
}

// A run's page follows the run while it runs: the step that runs with how long it has run and may run, how long each
// earlier step took, and the stream that reads the page again when the record changes.
func TestARunningSwitchoversPageShowsItsCurrentStepAndElapsedTimes(t *testing.T) {
	updated := time.Now().Add(-10 * time.Second)
	h := handler(t, liveSwitchoverAPI(t, runningSwitchover("sw-live", "target", updated)))
	w := request(h, "GET", "/clusters/cell/switchovers/sw-live", "viewer")
	page := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("HTTP %d", w.Code)
	}
	started := updated.Add(-3 * time.Minute).UTC().Format(time.RFC3339)
	for _, want := range []string{
		`data-stream="/events?follow=switchovers"`,
		`<span class="badge run">Running</span>`, `<a href="#step-precheck.third">precheck · third</a>`,
		// the running step counts on from its start, beside the time it may take
		`<time datetime="` + started + `" data-elapsed=""`, "of 30 min allowed",
		// a step that ran says how long it took
		"took 2 min",
		"The run wrote this record",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(page, "has written nothing since") {
		t.Error("a run that wrote its record seconds ago is called silent")
	}
}

// A record that says Running but that its run has not written for a while belongs to a command that may have ended
// without a word: the page says so instead of counting on.
func TestASwitchoverThatWroteNothingForAWhileSaysSo(t *testing.T) {
	h := handler(t, liveSwitchoverAPI(t, runningSwitchover("sw-live", "source", time.Now().Add(-10*time.Minute))))
	w := request(h, "GET", "/clusters/cell/switchovers/sw-live", "viewer")
	page := w.Body.String()
	for _, want := range []string{`class="banner warn"`, "has written nothing since", "switchover status --in"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

// The list follows its records too: a running run says which step it is at and how long it has run, a past one its
// outcome, how long it took and the step that failed.
func TestTheSwitchoversListShowsRunningAndPastRuns(t *testing.T) {
	updated := time.Now().Add(-5 * time.Second)
	prefix := "/apis/" + api.Group + "/" + api.Version + "/switchovers"
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != prefix {
			t.Errorf("unexpected upstream request %s", r.URL.Path)
			notFound(w)
			return
		}
		list(w, "Switchover", runningSwitchover("sw-live", "target", updated)+","+switchoverRolledBack, "")
	})
	w := request(h, "GET", "/switchovers", "viewer")
	page := w.Body.String()
	for _, want := range []string{
		`data-stream="/events?follow=switchovers"`,
		`<span class="badge run">Running</span>`, `href="/clusters/cell/switchovers/sw-live#step-precheck.third">precheck · third</a>`,
		`<time datetime="` + updated.Add(-20*time.Minute).UTC().Format(time.RFC3339) + `" data-elapsed=""`,
		`href="/clusters/cell/switchovers/20261129t101500z-k3f9#step-restore.orders">restore · orders</a>`, "32 min",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the list lacks %q", want)
		}
	}
}

// The fleet lists a run once, though both its source and its target hold a copy: the copy written last, with the
// clusters that hold one. A copy in the source keeps the run listed after its target is gone.
func TestTheFleetListsARunRecordedInBothClustersOnce(t *testing.T) {
	prefix := "/apis/" + api.Group + "/" + api.Version + "/switchovers"
	now := time.Now()
	serve := func(record string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == prefix {
				list(w, "Switchover", record, "")
				return
			}
			notFound(w)
		}
	}
	source := fleetTarget(t, "cell-a", serve(runningSwitchover("sw-live", "source", now.Add(-5*time.Second))))
	target := fleetTarget(t, "cell", serve(runningSwitchover("sw-live", "target", now.Add(-50*time.Second))))
	h, err := web.NewFleet([]web.FleetCluster{source, target}, web.Jobs{Enabled: false, Origin: ""})
	if err != nil {
		t.Fatal(err)
	}
	w := request(h, "GET", "/switchovers", "viewer")
	page := w.Body.String()
	if n := strings.Count(page, `<tr class="record-row`); n != 1 {
		t.Fatalf("%d rows for one run:\n%s", n, page)
	}
	for _, want := range []string{
		"1 switchover.", `href="/clusters/cell-a/switchovers/sw-live"`, "records in clusters cell-a (source) and cell (target)",
		`data-stream="/events?follow=switchovers"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the list lacks %q", want)
		}
	}
	// the target is gone: the source's copy remains
	gone := fleetTarget(t, "cell", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Unavailable", http.StatusServiceUnavailable)
	})
	h, err = web.NewFleet([]web.FleetCluster{source, gone}, web.Jobs{Enabled: false, Origin: ""})
	if err != nil {
		t.Fatal(err)
	}
	page = request(h, "GET", "/switchovers", "viewer").Body.String()
	if !strings.Contains(page, `href="/clusters/cell-a/switchovers/sw-live"`) || !strings.Contains(page, "record in cluster cell-a, the source") {
		t.Errorf("the source's copy is not listed:\n%s", page)
	}
}

// A Switchovers page's stream follows the cluster-wide Switchover records; it follows nothing else it is asked for.
func TestALiveStreamFollowsSwitchovers(t *testing.T) {
	prefix := "/apis/" + api.Group + "/" + api.Version + "/switchovers"
	h := handler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == prefix && r.URL.Query().Get("watch") == "true":
			fmt.Fprintln(w, `{"type":"MODIFIED","object":{"apiVersion":"backup.yoink-backup.org/v1alpha2","kind":"Switchover","metadata":{"name":"sw-live","resourceVersion":"8"}}}`)
		case r.URL.Path == prefix:
			list(w, "Switchover", "", "")
			return
		default:
			// the records the stream always follows: none changes here
			if r.URL.Query().Get("watch") != "true" {
				list(w, "Item", "", "")
				return
			}
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	code, event := firstEvent(t, h, "/events?follow=switchovers", "viewer")
	if code != http.StatusOK || event != "event: change\ndata: cell\n" {
		t.Fatalf("got %d %q", code, event)
	}
	if code, _ := firstEvent(t, h, "/events?follow=secrets", "viewer"); code != http.StatusBadRequest {
		t.Fatalf("a stream that follows secrets: HTTP %d", code)
	}
}
