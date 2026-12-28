package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const testOrigin = "https://yoink.example"

var formPage = place{Cluster: "alpha", Clusters: []string{"alpha"}}

func (c *guardedCluster) post(t *testing.T, origin string, fields url.Values) *httptest.ResponseRecorder {
	t.Helper()
	h := jobHandler(func(context.Context, string, jobRequest) (string, int) {
		t.Error("an action of two calls reached the starter of runs")
		return "", http.StatusBadRequest
	}, testOrigin, formPage, pages(formPage), func(context.Context, string) viewer { return viewer{} }, c.g)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/jobs?namespace=shop", strings.NewReader(fields.Encode()))
	r.Header.Set("Authorization", "Bearer alice")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func ordersPage() *dataSetPage {
	return &dataSetPage{Record: dataSetRecord{DataSet: statusview.DataSet{Namespace: "shop", Name: "orders"}, Place: formPage, Cluster: "alpha"}}
}

func formFields(f *confirmForm) url.Values {
	fields := url.Values{"reason": {"incident 7"}}
	for _, field := range f.Fields {
		fields.Set(field[0], field[1])
	}
	return fields
}

func TestThePreserveFormShowsThePlanAndConfirmsIt(t *testing.T) {
	c := newGuardedCluster(t)
	f := ordersPage().preserveForm(t.Context(), c.g, "alice", guardedPoint, "")
	plan := strings.Join(f.Plan, "\n")
	if f.Gap != "" || !strings.Contains(plan, "cannot be undone") || !strings.Contains(plan, "unencrypted") || len(c.writes()) != 0 {
		t.Fatalf("%+v %v", f, c.writes())
	}
	var html strings.Builder
	if err := pages(formPage).ExecuteTemplate(&html, "confirm-form", f); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`name="confirmation"`, `name="reason"`, `required`, "cannot be undone", "plan_preserve"} {
		if !strings.Contains(html.String(), want) {
			t.Errorf("the form lacks %s: %s", want, html.String())
		}
	}
	fields := formFields(f)
	for _, tc := range []struct {
		name, origin string
		change       func(url.Values)
		code         int
	}{
		{"no origin", "", func(url.Values) {}, http.StatusForbidden},
		{"foreign origin", "https://elsewhere.example", func(url.Values) {}, http.StatusForbidden},
		{"no confirmation", testOrigin, func(v url.Values) { v.Del("confirmation") }, http.StatusBadRequest},
		{"no reason", testOrigin, func(v url.Values) { v.Set("reason", " ") }, http.StatusBadRequest},
		{"an extra field", testOrigin, func(v url.Values) { v.Set("another", "true") }, http.StatusBadRequest},
	} {
		changed := url.Values{}
		for k, v := range fields {
			changed[k] = v
		}
		tc.change(changed)
		if w := c.post(t, tc.origin, changed); w.Code != tc.code || len(c.writes()) != 0 {
			t.Errorf("%s: %d %s %v", tc.name, w.Code, w.Body, c.writes())
		}
	}
	if w := c.post(t, testOrigin, fields); w.Code != http.StatusSeeOther || len(c.preservations(t)) != 1 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := c.post(t, testOrigin, fields); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "once") || len(c.preservations(t)) != 1 {
		t.Fatalf("sent twice: %d %s", w.Code, w.Body)
	}
	again := ordersPage().preserveForm(t.Context(), c.g, "alice", guardedPoint, "")
	if len(again.Fields) != 0 || !strings.Contains(again.Gap, "being preserved") {
		t.Fatalf("a point being preserved: %+v", again)
	}
}

func TestThePreserveFormOfACallerWithoutTheRightConfirmsNothing(t *testing.T) {
	c := newGuardedCluster(t)
	c.denied = []string{"create preservations"}
	f := ordersPage().preserveForm(t.Context(), c.g, "alice", guardedPoint, "")
	if len(f.Fields) != 0 || !strings.Contains(f.Gap, "may not create preservations") {
		t.Fatalf("%+v", f)
	}
}
