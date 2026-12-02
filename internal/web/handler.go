package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// Status is the registered DataSet and Restore view returned by the web API.
type Status = statusview.Status

//go:embed status.html status.css theme.js live.js yoink-mark.png points.html fleet.html navigation.html navigation.js runs.html records.html records.js dataset.html switchovers.html
var assets embed.FS

// pages parses the console's templates for one place of a console: a fleet's lists, a fleet's cluster, or a single
// cluster's console.
func pages(p place) *template.Template {
	return template.Must(template.New("status.html").Funcs(template.FuncMap{
		"prefix": p.Prefix,
		"frame":  p.frameOf,
		"crumbs": p.breadcrumbs,
		"crumb":  func(kind, label, href string) crumb { return crumb{kind, label, href} },
		// a list of points always names its cluster, as runs' does
		"points": func(cluster, namespace, dataSet string) string {
			filters := url.Values{}
			if dataSet != "" {
				filters.Set("dataset", dataSet)
			}
			return place{Fleet: true}.listHref("points", cluster, namespace, filters, "")
		},
		"pointSetHref": pointView.SetHref,
		"steps":        stepProgress,
		"upper":        strings.ToUpper,
		// a failure class in the platform's words: what happened and what to do
		"explain": func(c failure.Class) failure.Explanation { e, _ := failure.Explain(c); return e },
		"outcome": func(phase string) string {
			return map[string]string{"ok": "succeeded", "fail": "failed", "run": "running", "off": "pending"}[statusTone(phase)]
		},
		"unix": func(t *metav1.Time) int64 {
			if t == nil {
				return 0
			}
			return t.Unix()
		},
		"ago": func(t *metav1.Time) string { return age(t, time.Now()) },
		// a time a week or more away, which its relative words say by its date alone
		"dated": func(t *metav1.Time) bool { return dated(t, time.Now()) },
		// a state's pill: status for a state word, pill for a tone the caller decided; progress and titled add to it
		"status":        statusPill,
		"pill":          tonedPill,
		"progress":      progressOf,
		"titled":        titled,
		"conditionPill": conditionPill,
		// a finished restore's outcome in the words of its run's page: a restore test that succeeded passed
		"finishedWord": func(r statusview.FinishedRestore) string {
			if r.Phase == api.Succeeded && r.Mode != api.ModeBeside && r.Mode != api.ModeInto {
				return "Passed"
			}
			return r.Phase
		},
		// a data set's finished restores as every list of runs shows them: the newest first
		"newestFirst": func(r []statusview.FinishedRestore) []statusview.FinishedRestore {
			r = slices.Clone(r)
			slices.Reverse(r)
			return r
		},
		"label": viewLabel,
		// view is a section's list in this place's cluster, at a record's fragment; list is the same in any cluster
		"view": func(view, namespace, fragment string) string {
			return p.listHref(view, p.Cluster, namespace, nil, fragment)
		},
		"list": func(view, cluster, namespace string) string { return p.listHref(view, cluster, namespace, nil, "") },
		"runs": p.runsHref,
		"run":  p.runHref,
		// dict passes several values to a template
		"dict": func(pairs ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(pairs); i += 2 {
				m[pairs[i].(string)] = pairs[i+1]
			}
			return m
		},
		"stepname":  func(s *statusview.RunStep) string { return stepName(*s) },
		"dur":       func(from, to time.Time) string { return duration(to.Sub(from)) },
		"every":     every,
		"contains":  strings.Contains,
		"firstOf":   firstOf,
		"selection": selection,
		"join":      strings.Join,
		"everyOf":   everyOf,
		"ref":       func(t metav1.Time) *metav1.Time { return &t },
		"bytes":     api.ByteSize,
		// how long a restore's copy admitted addresses beyond its allowed ones
		"exposure": func(s *int64) string {
			if *s == 0 {
				return "never exposed beyond its allowed addresses"
			}
			return "exposed beyond its allowed addresses for " + duration(time.Duration(*s)*time.Second)
		},
		"since":   func(t *metav1.Time) string { return duration(time.Since(t.Time)) },
		"seconds": func(s int64) string { return duration(time.Duration(s) * time.Second) },
		"instant": func(t *metav1.Time) string {
			if t == nil {
				return ""
			}
			return t.UTC().Format(time.RFC3339)
		},
		"confirmed": confirmationPoint,
		"date": func(t *metav1.Time) string {
			if t == nil || t.IsZero() {
				return "Not reported"
			}
			return t.UTC().Format("2006-01-02 15:04:05 UTC")
		},
	}).ParseFS(assets, "status.html", "points.html", "fleet.html", "navigation.html", "runs.html", "records.html", "dataset.html", "switchovers.html"))
}

// NewHandler serves one cluster through its Kubernetes Service IP and mounted CA bundle.
// Each request creates its own client over a shared TLS transport, with only its caller's credential.
func NewHandler(cluster, address, caFile string, jobs Jobs) (http.Handler, error) {
	host, port, err := net.SplitHostPort(address)
	number, parseErr := strconv.Atoi(port)
	if err != nil || parseErr != nil || number < 1 || number > 65535 || net.ParseIP(host) == nil {
		return nil, errors.New("the Kubernetes service IP and port are required")
	}
	cert, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	c, err := clusterHandler(cluster, "", "https://"+address, cert, jobs, false, nil, []string{cluster})
	if err != nil {
		return nil, err
	}
	return c.handler, nil
}

// clusterConsole is one cluster's console: its lists (page), which a fleet serves below its own lists with the cluster in
// the query, its reads for the fleet's lists, its live feed and who the caller is there.
type clusterConsole struct {
	runs    runReader
	points  func(ctx context.Context, token, namespace, dataSet string) pointIndex
	handler http.Handler
	page    http.HandlerFunc
	read    func(context.Context, string, string) (Status, error)
	follow  follower
	logs    logFollower
	who     func(context.Context, string) viewer
	rights  http.HandlerFunc
	// switchovers reads the cluster's Switchover records; place is where the cluster's pages are
	switchovers switchoverReader
	place       place
}

// pageSecurity is every HTML page's content security policy: its own styles, scripts, images and live stream only.
const pageSecurity = "default-src 'none'; style-src 'self'; img-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func htmlHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", pageSecurity)
}

// listRedirect sends a fleet cluster's own list (/clusters/<cluster>/<list>), as links from earlier versions name it, to
// the fleet's list of that cluster.
func listRedirect(cluster string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		query.Set("cluster", cluster)
		path := findSection(viewOf(r.URL.Path)).Path
		if r.URL.Path == "/restores" {
			path = "/runs" // the Runs list every restore
		}
		http.Redirect(w, r, withQuery(path, query), http.StatusMovedPermanently)
	}
}

func clusterHandler(cluster, kubeContext, server string, cert []byte, jobs Jobs, fleet bool, logExplore *LogExplore, clusters []string) (*clusterConsole, error) {
	enableJobs, jobOrigin := jobs.Enabled, jobs.Origin
	if err := logExplore.validate(); err != nil {
		return nil, err
	}
	here := place{Fleet: fleet, Clusters: clusters, Cluster: cluster, KubeContext: kubeContext}
	page := pages(here)
	if cluster == "" {
		return nil, errors.New("the cluster is required")
	}
	if jobOrigin != "" {
		origin, err := url.Parse(jobOrigin)
		if !enableJobs || err != nil || origin.Scheme != "https" || origin.Hostname() == "" || jobOrigin != "https://"+origin.Host {
			return nil, errors.New("the job origin requires enabled jobs and an HTTPS origin without a path")
		}
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		return nil, errors.New("the cluster CA bundle contains no certificates")
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	cfg := &rest.Config{Host: server, UserAgent: "yoink-web"}
	callerClient := func(token string) *http.Client {
		return &http.Client{
			Transport:     transport.NewBearerAuthRoundTripper(token, base),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	core := func(token string) (kubernetes.Interface, error) {
		return kubernetes.NewForConfigAndClient(cfg, callerClient(token))
	}
	dynamicClient := func(token string) (dynamic.Interface, error) {
		return dynamic.NewForConfigAndClient(cfg, callerClient(token))
	}
	who := func(ctx context.Context, token string) viewer {
		client, err := core(token)
		if err != nil {
			return viewer{Why: err.Error()}
		}
		return readViewer(ctx, client)
	}
	readStatus := func(ctx context.Context, token, namespace string) (Status, error) {
		client, err := dynamicClient(token)
		if err != nil {
			return Status{}, err
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		s, err := statusview.ReadStatus(ctx, client, cluster, namespace)
		if err == nil {
			err = readProcedureRuns(ctx, client, &s, namespace)
		}
		if err == nil {
			if people, err := core(token); err == nil {
				readDataSetEvents(ctx, client, people, &s, namespace)
			}
		}
		return s, err
	}
	serveStatus := func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		namespace, valid := scopeNamespace(query)
		if err != nil || !valid {
			writeError(w, http.StatusBadRequest)
			return
		}
		viewerRead := make(chan viewer, 1)
		if r.URL.Path != "/api/v1/status" {
			go func() { viewerRead <- who(r.Context(), token) }()
		}
		s, err := readStatus(r.Context(), token, namespace)
		if err != nil {
			switch {
			case apierrors.IsUnauthorized(err):
				writeError(w, http.StatusUnauthorized)
			case apierrors.IsForbidden(err):
				if r.URL.Path != "/api/v1/status" {
					view := viewOf(r.URL.Path)
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(http.StatusForbidden)
					_ = page.ExecuteTemplate(w, "denied", deniedView{here.frameOf(view, cluster, namespace, nil, <-viewerRead), cluster, namespace, view})
					return
				}
				writeError(w, http.StatusForbidden)
			case r.URL.Path == "/api/v1/status" && errors.Is(err, context.DeadlineExceeded):
				writeError(w, http.StatusGatewayTimeout)
			case r.URL.Path == "/api/v1/status":
				writeError(w, http.StatusBadGateway)
			default:
				readFailed(w, r, page, cluster, err)
			}
			return
		}
		if r.URL.Path != "/api/v1/status" {
			view := newDashboard(s, here)
			view.View = viewOf(r.URL.Path)
			view.Viewer = <-viewerRead
			servePage(w, r, page, "status.html", view, http.StatusOK)
			return
		}
		var b bytes.Buffer
		if err := json.NewEncoder(&b).Encode(s); err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = b.WriteTo(w)
	}
	clients := func(token string) (kubernetes.Interface, dynamic.Interface, error) {
		client, err := core(token)
		if err != nil {
			return nil, nil, err
		}
		dyn, err := dynamicClient(token)
		return client, dyn, err
	}
	follow := followCluster(dynamicClient)
	// points' files, which the console and the MCP server read with the caller's token
	files := pointFiles{cfg: cfg, client: callerClient}
	rights := serveRights(core)
	mux := http.NewServeMux()
	if fleet {
		// the fleet serves this cluster's lists with the cluster in their query
		for _, s := range sections {
			path := s.Path
			if path == "/" {
				path = "/{$}"
			}
			mux.HandleFunc("GET "+path, listRedirect(cluster))
		}
		mux.HandleFunc("GET /restores", listRedirect(cluster))
	} else {
		mux.HandleFunc("GET /{$}", serveStatus)
		mux.HandleFunc("GET /datasets", serveStatus)
		mux.HandleFunc("GET /restores", restoresRedirect(cluster))
		mux.HandleFunc("GET /events", serveEvents([]string{cluster}, map[string]follower{cluster: follow}, map[string]logFollower{cluster: followLog(core)}))
		mux.HandleFunc("GET /access", rights)
	}
	mux.HandleFunc("GET /api/v1/status", serveStatus)
	mux.HandleFunc("GET /restore-request.json", restoreExport(cluster, cfg, callerClient))
	var start jobStarter
	if enableJobs {
		start = manualJobs(cluster, here.kubectlStart(), cfg, callerClient, fleet)
		mux.HandleFunc("POST /api/v1/jobs", jobHandler(start, "", here, page, who))
		if jobOrigin != "" {
			mux.HandleFunc("POST /jobs", jobHandler(start, jobOrigin, here, page, who))
		}
	}
	// a fleet serves each cluster's MCP server below the cluster's path (/clusters/<cluster>/mcp) with the tools that read;
	// the tools that start or stop runs stay with a cluster's own console
	mcpStart := start
	if fleet {
		mcpStart = nil
	}
	mux.HandleFunc("POST /mcp", statusMCP(readStatus, mcpStart, &mcpPoints{files: files, clients: clients, cluster: cluster}))
	for _, name := range assetNames {
		mux.HandleFunc("GET /assets/"+name, serveAsset(name))
	}
	console := &clusterConsole{handler: mux, page: serveStatus, read: readStatus, follow: follow, logs: followLog(core), who: who, rights: rights, runs: func(ctx context.Context, token string, s Status, dataset string) runIndex {
		client, err := core(token)
		if err != nil {
			return runIndex{Notice: "Job history unavailable"}
		}
		index := readRuns(ctx, client, s, dataset)
		if logExplore != nil {
			now := time.Now()
			for _, ds := range s.DataSets {
				if dataset == "" || dataset == ds.Name {
					index.Histories = append(index.Histories, archiveHistory{ds.Namespace, ds.Name, logExplore.history(s.Cluster, ds, now)})
				}
			}
		}
		return index
	}}
	console.place = here
	console.switchovers = func(ctx context.Context, token string) ([]v1alpha2.Switchover, error) {
		client, err := dynamicClient(token)
		if err != nil {
			return nil, err
		}
		return statusview.ReadSwitchovers(ctx, client)
	}
	if !fleet {
		consoles := map[string]*clusterConsole{cluster: console}
		single := fleetOverview([]string{cluster}, consoles, page)
		mux.HandleFunc("GET /runs", single)
		mux.HandleFunc("GET /points", single)
		mux.HandleFunc("GET /switchovers", serveSwitchovers([]string{cluster}, consoles, page))
	}
	console.points = func(ctx context.Context, token, namespace, dataSet string) pointIndex {
		_, dyn, err := clients(token)
		if err != nil {
			return pointIndex{Notice: "The archive API does not answer, so the points cannot be shown now."}
		}
		return readPoints(ctx, dyn, here, cluster, namespace, dataSet)
	}
	run := showRun(page, clients, here, logExplore, who, jobs)
	dataSet := showDataSet(page, readStatus, console.runs, here, who, clients, jobs)
	mux.HandleFunc("GET /namespaces/{namespace}/runs/{name}", run)
	mux.HandleFunc("GET /namespaces/{namespace}/datasets/{name}", dataSet)
	point := showPoint(page, clients, readStatus, here, who, jobs.Holders)
	mux.HandleFunc("GET /namespaces/{namespace}/datasets/{name}/points/{run}", point)
	download := servePointDownload(files)
	mux.HandleFunc("GET /namespaces/{namespace}/datasets/{name}/points/{run}/download", download)
	switchover := showSwitchover(page, dynamicClient, here, who)
	mux.HandleFunc("GET /switchovers/{name}", switchover)
	if !fleet {
		// a single cluster's console serves a run, a data set and a point at the same paths as a fleet's
		mux.HandleFunc("GET /clusters/"+cluster+"/namespaces/{namespace}/runs/{name}", run)
		mux.HandleFunc("GET /clusters/"+cluster+"/namespaces/{namespace}/datasets/{name}", dataSet)
		mux.HandleFunc("GET /clusters/"+cluster+"/namespaces/{namespace}/datasets/{name}/points/{run}", point)
		mux.HandleFunc("GET /clusters/"+cluster+"/namespaces/{namespace}/datasets/{name}/points/{run}/download", download)
		mux.HandleFunc("GET /clusters/"+cluster+"/switchovers/{name}", switchover)
	}
	mux.HandleFunc("GET /runs/detail", runDetailRedirect(here))
	return console, nil
}

// assetNames are the console's stylesheet, scripts and images, served below /assets/.
var assetNames = []string{"status.css", "theme.js", "navigation.js", "live.js", "records.js", "yoink-mark.png"}

func serveAsset(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, assets, name) }
}

// The API server verifies the caller. Identity headers, cookies and pod credentials never select a client.
func bearer(h http.Header) string {
	fields := h.Values("Authorization")
	if len(fields) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(fields[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.ContainsAny(token, " ,\t\r\n") {
		return ""
	}
	return token
}

func writeError(w http.ResponseWriter, code int) {
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	http.Error(w, http.StatusText(code), code)
}

// readDataSetEvents adds the Events on the data sets, where the person may list Events: they are any app's in the
// namespace, which the console shows only to who may read them there anyway.
func readDataSetEvents(ctx context.Context, client dynamic.Interface, people kubernetes.Interface, s *Status, namespace string) {
	if !mayListEvents(ctx, people, namespace) {
		where := namespace
		if where == "" {
			where = "every namespace"
		}
		s.EventsNote = "Events need the right to list Events in " + where + "; the data set's status above carries the same facts."
		s.EventsDenied = true
		return
	}
	found, err := statusview.ReadEvents(ctx, client, namespace, "involvedObject.kind=DataSet")
	if err != nil {
		s.EventsNote = "The cluster's Events could not be read."
		return
	}
	s.DataSetEvents = map[string][]statusview.Event{}
	for _, e := range found {
		s.DataSetEvents[e.Namespace+"/"+e.Object] = append(s.DataSetEvents[e.Namespace+"/"+e.Object], e)
	}
}

// readProcedureRuns adds the Backups of the DataSets and their tiers, as far as the caller
// may read them: a caller without Backups gets BackupsUnreadable, and a tier it may not read is missing.
func readProcedureRuns(ctx context.Context, client dynamic.Interface, s *Status, namespace string) error {
	tiers := map[string]bool{}
	for _, set := range s.DataSets {
		if set.Tier != "" {
			tiers[set.Tier] = true
		}
	}
	if len(s.DataSets) == 0 {
		return nil
	}
	backups, version, err := statusview.ReadBackups(ctx, client, s.Cluster, namespace)
	switch {
	case apierrors.IsForbidden(err) || apierrors.IsNotFound(err):
		s.BackupsUnreadable = true
	case err != nil:
		return err
	default:
		s.Backups, s.BackupVersion = backups, version
	}
	s.Tiers = map[string]statusview.Tier{}
	for tier := range tiers {
		if found, err := statusview.ReadTier(ctx, client, tier); err == nil {
			s.Tiers[tier] = found
		}
	}
	return nil
}
