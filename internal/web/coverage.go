package web

import (
	"context"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
)

// coverageTimeout bounds one cluster's coverage read, which lists every subject its enrollment policies select.
const coverageTimeout = 20 * time.Second

// coverageReader reads with the caller's token which stores of a cluster have no backup.
type coverageReader func(ctx context.Context, token, namespace string) (enrollment.CoverageReport, error)

// readCoverage is a cluster's coverageReader. It asks for one object per namespace and procedure, so its clients may
// ask faster than a client's default.
func readCoverage(cluster string, cfg *rest.Config, callerClient func(string) *http.Client) coverageReader {
	fast := rest.CopyConfig(cfg)
	fast.QPS, fast.Burst = 50, 100
	return func(ctx context.Context, token, namespace string) (enrollment.CoverageReport, error) {
		ctx, cancel := context.WithTimeout(ctx, coverageTimeout)
		defer cancel()
		client := callerClient(token)
		// discovery takes no context: the client bounds each of its requests
		client.Timeout = coverageTimeout
		disco, err := discovery.NewDiscoveryClientForConfigAndClient(fast, client)
		if err != nil {
			return enrollment.CoverageReport{}, err
		}
		meta, err := metadata.NewForConfigAndClient(fast, client)
		if err != nil {
			return enrollment.CoverageReport{}, err
		}
		platform, err := dynamic.NewForConfigAndClient(fast, client)
		if err != nil {
			return enrollment.CoverageReport{}, err
		}
		return enrollment.Controller{Cluster: cluster, Discovery: disco, Metadata: meta, Platform: platform}.Coverage(ctx, namespace)
	}
}

// clusterCoverage is one cluster's part of the Coverage page: its report, or the state that keeps it from one, with Why.
type clusterCoverage struct {
	Cluster, State, Why string
	Report              *enrollment.CoverageReport
	Place               place
}

// Complete says that the caller could read everything the report is made of.
func (c clusterCoverage) Complete() bool { return c.Report != nil && len(c.Report.Unread) == 0 }

// Href is a listed subject's data set's page, empty when it has none.
func (c clusterCoverage) Href(s enrollment.Subject) string {
	if s.DataSet == "" {
		return ""
	}
	return c.Place.dataSetHref(c.Cluster, s.Namespace, s.DataSet)
}

type coverageView struct {
	View                string
	Viewer              viewer
	Selected, Namespace string
	Results             []clusterCoverage
	namespaces          []string
}

// Namespaces are those of the listed subjects, nil when no cluster reported. The one asked for is always among them: a
// namespace without a listed subject still holds what the caller can read.
func (v coverageView) Namespaces() []string {
	if v.namespaces == nil || v.Namespace == "" || slices.Contains(v.namespaces, v.Namespace) {
		return v.namespaces
	}
	return slices.Sorted(slices.Values(append(slices.Clone(v.namespaces), v.Namespace)))
}

// coveragePage serves the stores without a backup of the console's clusters in scope, each read on its own, so that one
// that fails hides no other.
func coveragePage(names []string, consoles map[string]*clusterConsole, display *template.Template) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		namespace, valid := scopeNamespace(query)
		if err != nil || !valid || len(query["cluster"]) > 1 {
			writeError(w, http.StatusBadRequest)
			return
		}
		selected := query.Get("cluster")
		if selected == "" && len(names) == 1 {
			selected = names[0]
		}
		visible := names
		if selected != "" {
			// a cluster the console does not have shows nothing rather than another scope
			visible = slices.DeleteFunc([]string{selected}, func(name string) bool { return consoles[name] == nil })
		}
		v := coverageView{View: "coverage", Selected: selected, Namespace: namespace, Results: make([]clusterCoverage, len(visible))}
		asked := names[0]
		if len(visible) > 0 {
			asked = visible[0]
		}
		var group sync.WaitGroup
		group.Go(func() { v.Viewer = consoles[asked].who(r.Context(), token) })
		for i, name := range visible {
			result := &v.Results[i]
			result.Cluster, result.Place = name, consoles[name].place
			group.Go(func() {
				report, err := consoles[name].coverage(r.Context(), token, namespace)
				switch {
				case err == nil:
					result.Report = &report
				case apierrors.IsForbidden(err):
					result.State, result.Why = "Access denied", err.Error()
				case apierrors.IsUnauthorized(err):
					result.State = "Sign-in required"
				case errors.Is(err, context.DeadlineExceeded):
					result.State, result.Why = "Unavailable", "The cluster did not answer in time."
				default:
					result.State, result.Why = "Unavailable", err.Error()
				}
			})
		}
		group.Wait()
		for _, result := range v.Results {
			if result.Report == nil {
				continue
			}
			if v.namespaces == nil {
				v.namespaces = []string{}
			}
			for _, list := range [][]enrollment.Subject{result.Report.Unprotected, result.Report.OptedOut, result.Report.Unknown} {
				for _, s := range list {
					if !slices.Contains(v.namespaces, s.Namespace) {
						v.namespaces = append(v.namespaces, s.Namespace)
					}
				}
			}
		}
		slices.Sort(v.namespaces)
		servePage(w, r, display, "coverage", v, http.StatusOK)
	}
}
