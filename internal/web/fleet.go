package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
)

// FleetCluster contains only public connection information supplied by the platform.
// Kubernetes authorizes each request with its caller's credential.
type FleetCluster struct {
	Name       string      `json:"name"`
	Server     string      `json:"server"`
	CAData     []byte      `json:"caData"`
	LogExplore *LogExplore `json:"logExplore,omitempty"`
	// KubeContext is the kubeconfig context a person's kubectl names the cluster by, in the commands the console
	// offers to copy; the cluster's name when empty.
	KubeContext string `json:"kubeContext,omitempty"`
}

type fleetResult struct {
	Cluster  string      `json:"cluster"`
	State    string      `json:"state"`
	Status   *Status     `json:"status,omitempty"`
	Runs     runIndex    `json:"-"`
	Points   pointIndex  `json:"-"`
	Activity []operation `json:"-"`
}

// listedDataSets indexes the data sets the viewer can open in this cluster.
func (r fleetResult) listedDataSets() map[string]bool {
	if r.Status == nil {
		return nil
	}
	sets := make(map[string]bool, len(r.Status.DataSets))
	for _, set := range r.Status.DataSets {
		sets[set.Namespace+"/"+set.Name] = true
	}
	return sets
}

type fleetView struct {
	Viewer    viewer        `json:"-"`
	RunFilter runFilter     `json:"-"`
	Query     url.Values    `json:"-"`
	Clusters  []string      `json:"-"`
	DataSet   string        `json:"-"`
	Selected  string        `json:"-"`
	View      string        `json:"-"`
	Namespace string        `json:"namespace,omitempty"`
	Results   []fleetResult `json:"clusters"`
}

type listNotice struct {
	Message  string
	Clusters []string
	Warning  bool
}

// ListNotices groups matching explanations for incomplete Runs and Recovery points lists.
func (v fleetView) ListNotices() []listNotice {
	return groupListNotices(v.Results, func(result fleetResult) (string, string, bool) {
		if v.View == "points" {
			return result.Cluster, result.Points.Notice, true
		}
		message := result.Runs.Notice
		if result.State != "Available" {
			message = result.State + ". " + viewLabel(v.View) + " could not be listed."
		}
		return result.Cluster, message, result.State != "Available"
	})
}

func groupListNotices[T any](results []T, describe func(T) (cluster, message string, warning bool)) []listNotice {
	var notices []listNotice
	indices := make(map[string]int)
	for _, result := range results {
		cluster, message, warning := describe(result)
		if message == "" {
			continue
		}
		i, found := indices[message]
		if !found {
			i = len(notices)
			indices[message] = i
			notices = append(notices, listNotice{Message: message, Warning: warning})
		}
		notices[i].Clusters = append(notices[i].Clusters, cluster)
	}
	return notices
}

// LocationLabel names the parts of a record's location not already selected in the scope bar.
func (v fleetView) LocationLabel(cluster, namespace string) string {
	var labels []string
	if namespace != v.Namespace {
		labels = append(labels, namespace)
	}
	if cluster != v.Selected {
		labels = append(labels, cluster)
	}
	return strings.Join(labels, " · ")
}

// LoadFleet reads the platform-owned JSON inventory and builds the console routes.
func LoadFleet(path string, jobs Jobs) (http.Handler, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var targets []FleetCluster
	if err := json.Unmarshal(raw, &targets); err != nil {
		return nil, err
	}
	return NewFleet(targets, jobs)
}

// NewFleet mounts the same authorized cluster operations under stable, distinct paths. The lists are the fleet's, with
// the cluster and namespace in their query: a list of one cluster is that cluster's own page.
func NewFleet(targets []FleetCluster, jobs Jobs) (http.Handler, error) {
	if len(targets) == 0 {
		return nil, errors.New("the fleet needs at least one cluster")
	}
	mux := http.NewServeMux()
	consoles := map[string]*clusterConsole{}
	var names []string
	for _, target := range targets {
		if len(validation.IsDNS1123Label(target.Name)) > 0 || slices.Contains(names, target.Name) {
			return nil, fmt.Errorf("invalid or duplicate fleet cluster %q", target.Name)
		}
		names = append(names, target.Name)
	}
	followers, logs := map[string]follower{}, map[string]logFollower{}
	var mcp mcpServer
	for _, target := range targets {
		u, err := url.Parse(target.Server)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
			return nil, fmt.Errorf("cluster %s requires an HTTPS API origin", target.Name)
		}
		prefix := "/clusters/" + target.Name
		c, err := clusterHandler(target.Name, target.KubeContext, target.Server, target.CAData, jobs, true, target.LogExplore, names)
		if err != nil {
			return nil, fmt.Errorf("cluster %s: %w", target.Name, err)
		}
		consoles[target.Name] = c
		mcp.clusters = append(mcp.clusters, c.tools)
		followers[target.Name], logs[target.Name] = c.follow, c.logs
		mux.Handle(prefix+"/", http.StripPrefix(prefix, c.handler))
	}
	for _, name := range assetNames {
		mux.HandleFunc("GET /assets/"+name, serveAsset(name))
	}

	listing := fleetOverview(names, consoles, pages(place{Fleet: true, Clusters: names}))
	// a list of one cluster is the cluster's own page, with its actions
	lists := func(w http.ResponseWriter, r *http.Request) {
		if query := r.URL.Query(); len(query["cluster"]) == 1 {
			if c := consoles[query.Get("cluster")]; c != nil {
				c.page(w, r)
				return
			}
		}
		listing(w, r)
	}
	mux.HandleFunc("GET /{$}", lists)
	mux.HandleFunc("GET /datasets", lists)
	mux.HandleFunc("GET /restores", restoresRedirect(""))
	mux.HandleFunc("GET /runs", listing)
	mux.HandleFunc("GET /points", listing)
	mux.HandleFunc("GET /coverage", coveragePage(names, consoles, pages(place{Fleet: true, Clusters: names})))
	mux.HandleFunc("GET /api/v1/status", listing)
	mux.Handle("POST /mcp", mcp)
	mux.HandleFunc("GET /events", serveEvents(names, followers, logs))
	mux.HandleFunc("GET /access", func(w http.ResponseWriter, r *http.Request) {
		c := consoles[r.URL.Query().Get("cluster")]
		if c == nil || len(r.URL.Query()["cluster"]) != 1 {
			writeError(w, http.StatusBadRequest)
			return
		}
		c.rights(w, r)
	})
	return mux, nil
}

// fleetReadTimeout bounds one cluster's read among several, so that a slow one holds up no other for long.
const fleetReadTimeout = 8 * time.Second

// readState says in the console's words how a read of a cluster ended.
func readState(err error) string {
	switch {
	case err == nil:
		return "Available"
	case apierrors.IsForbidden(err):
		return "Access denied"
	case apierrors.IsUnauthorized(err):
		return "Sign-in required"
	}
	return "Unavailable"
}

func fleetOverview(names []string, consoles map[string]*clusterConsole, display *template.Template) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		ns, valid := scopeNamespace(query)
		selected := query.Get("cluster")
		if err != nil || !valid || len(query["cluster"]) > 1 {
			writeError(w, http.StatusBadRequest)
			return
		}
		if selected == "" && len(names) == 1 {
			// a single cluster's console: the cluster is the scope
			selected = names[0]
		}
		api := r.URL.Path == "/api/v1/status"
		if selected != "" && consoles[selected] == nil && api {
			writeError(w, http.StatusNotFound)
			return
		}
		dataset := query.Get("dataset")
		if query.Has("dataset") && ((r.URL.Path != "/runs" && r.URL.Path != "/points") || ns == "" || len(query["dataset"]) != 1 || len(validation.IsDNS1123Subdomain(dataset)) != 0) {
			writeError(w, http.StatusBadRequest)
			return
		}
		visible := names
		if selected != "" {
			// a cluster the console does not have shows nothing rather than another scope
			visible = slices.DeleteFunc([]string{selected}, func(name string) bool { return consoles[name] == nil })
		}
		v := fleetView{Clusters: names, DataSet: dataset, Namespace: ns, Selected: selected, View: viewOf(r.URL.Path), Results: make([]fleetResult, len(visible)),
			RunFilter: parseRunFilter(query), Query: query}
		var group sync.WaitGroup
		if !api {
			// who the caller is, as the chosen cluster or the first one says
			asked := names[0]
			if len(visible) > 0 {
				asked = visible[0]
			}
			group.Go(func() { v.Viewer = consoles[asked].who(r.Context(), token) })
		}
		for i, name := range visible {
			result := &v.Results[i]
			result.Cluster = name
			if r.URL.Path == "/points" {
				// The archive has its own availability and permissions.
				group.Go(func() {
					ctx, cancel := context.WithTimeout(r.Context(), fleetReadTimeout)
					defer cancel()
					result.Points = consoles[name].points(ctx, token, ns, dataset)
				})
			}
			group.Go(func() {
				// Bound a slow cluster independently of the other targets.
				ctx, cancel := context.WithTimeout(r.Context(), fleetReadTimeout)
				defer cancel()
				s, err := consoles[name].read(ctx, token, ns)
				result.State = readState(err)
				if err != nil {
					return
				}
				result.Status = &s
				switch r.URL.Path {
				case "/runs":
					result.Runs = consoles[name].runs(ctx, token, s, dataset)
				case "/", "/datasets", "/api/v1/status":
					result.Activity = newDashboard(s, place{Fleet: true, Clusters: names, Cluster: name}).Activity
					for i := range result.Activity {
						result.Activity[i].Cluster = name
					}
				}
			})
		}
		group.Wait()
		if api {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
			return
		}
		page := map[string]string{"/runs": "runs", "/points": "points"}[r.URL.Path]
		if page == "" {
			page = "fleet"
		}
		servePage(w, r, display, page, v, http.StatusOK)
	}
}

// ReportingClusters counts the clusters in scope whose status the console could read.
func (v fleetView) ReportingClusters() int {
	count := 0
	for _, result := range v.Results {
		if result.Status != nil {
			count++
		}
	}
	return count
}

// Stream is the live stream of the fleet's list: its clusters, from the versions each was read at.
func (v fleetView) Stream() string {
	var statuses []*Status
	for _, r := range v.Results {
		statuses = append(statuses, r.Status)
	}
	return place{Fleet: true, Clusters: v.Clusters}.streamHref(v.Selected, v.Namespace, statuses...)
}
