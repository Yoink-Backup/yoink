package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A page its template cannot build answers with a page that says so and why, never a bare status.
func TestAPageTheTemplateCannotBuildSaysWhy(t *testing.T) {
	w := httptest.NewRecorder()
	servePage(w, httptest.NewRequest("GET", "/datasets?cluster=east", nil), pages(fleetPlace), "status", "no pill", http.StatusOK)
	body := w.Body.String()
	if w.Code != http.StatusInternalServerError || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("code %d, type %q", w.Code, w.Header().Get("Content-Type"))
	}
	for _, want := range []string{"<h1>The console could not build this page</h1>", `executing &#34;status&#34;`, "can&#39;t evaluate field Tone", "HTTP 500",
		`<a href="/datasets?cluster=east">Try again</a>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s:\n%s", want, body)
		}
	}
}
