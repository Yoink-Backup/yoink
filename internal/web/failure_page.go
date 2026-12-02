package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
)

// pageFailure is a page the console could not show: what failed and why, in the words of the cluster or of the template
// that could not be built, and where to go on.
type pageFailure struct {
	Code    int
	Heading string
	Cause   string
	Path    string
}

// Title is the failure page's title.
func (f pageFailure) Title() string { return f.Heading + " · Yoink!" }

// failPage answers a request whose page the console could not show with a page that says what failed and why, and
// logs it: the person sees the cause, and the console's log keeps it. A failure page that cannot be built either
// falls back to the same words as plain text.
func failPage(w http.ResponseWriter, r *http.Request, page *template.Template, code int, heading string, cause error) {
	slog.Error("console page failed", "path", r.URL.Path, "status", code, "error", cause)
	f := pageFailure{Code: code, Heading: heading, Cause: cause.Error(), Path: r.URL.RequestURI()}
	var out bytes.Buffer
	if err := page.ExecuteTemplate(&out, "failure", f); err != nil {
		http.Error(w, heading+": "+f.Cause, code)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = out.WriteTo(w)
}

// servePage builds a page from its template and data and answers with it and its code; a page the template cannot
// build is a failure page that names the template's error.
func servePage(w http.ResponseWriter, r *http.Request, page *template.Template, name string, data any, code int) {
	var out bytes.Buffer
	if err := page.ExecuteTemplate(&out, name, data); err != nil {
		failPage(w, r, page, http.StatusInternalServerError, "The console could not build this page", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = out.WriteTo(w)
}

// readFailed answers a page whose read of a cluster failed: a timeout as such, any other error with the cluster's
// answer.
func readFailed(w http.ResponseWriter, r *http.Request, page *template.Template, cluster string, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		failPage(w, r, page, http.StatusGatewayTimeout, "Cluster "+cluster+" did not answer in time", err)
		return
	}
	failPage(w, r, page, http.StatusBadGateway, "Cluster "+cluster+" did not answer the console's read", err)
}

// clientFailed answers a page whose clients for the person's sign-in the console could not make.
func clientFailed(w http.ResponseWriter, r *http.Request, page *template.Template, cluster string, err error) {
	failPage(w, r, page, http.StatusInternalServerError, "The console could not connect to cluster "+cluster, fmt.Errorf("making its client: %w", err))
}
