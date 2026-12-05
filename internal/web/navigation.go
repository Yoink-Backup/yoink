package web

import (
	"maps"
	"net/url"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// scopeNamespace is the namespace a page or a watch is limited to. None, or an empty one, as the scope form sends its
// "All namespaces", is every namespace the caller may read.
func scopeNamespace(query url.Values) (string, bool) {
	values := query["namespace"]
	switch {
	case len(values) == 0:
		return "", true
	case len(values) > 1:
		return "", false
	}
	return values[0], values[0] == "" || statusview.ValidNamespace(values[0])
}

// place is where a console's pages are: a fleet's (Fleet), whose lists take the cluster from their query, or a single
// cluster's console, whose lists show its one cluster. Clusters are the console's clusters, for the scope bar. Cluster
// is the cluster a page of a fleet's cluster console shows, whose actions and APIs live below Prefix.
type place struct {
	Fleet    bool
	Clusters []string
	Cluster  string
	// KubeContext is the cluster's kubeconfig context, which the commands to copy name; the cluster's name when empty.
	KubeContext string
}

// kubectl is the start of a kubectl command against the place's cluster in a namespace.
func (p place) kubectl(namespace string) string { return p.kubectlStart() + " -n " + namespace }

// kubectlStart is a kubectl command against the place's cluster, by its kubeconfig context or its name.
func (p place) kubectlStart() string {
	context := p.KubeContext
	if context == "" {
		context = p.Cluster
	}
	return "kubectl --context " + context
}

// Prefix is where the cluster's own endpoints (jobs, recovery points, exports, runs' details) are: below
// /clusters/<cluster> on a fleet console, at the root of a single cluster's.
func (p place) Prefix() string {
	if p.Fleet && p.Cluster != "" {
		return "/clusters/" + p.Cluster
	}
	return ""
}

// section is one entry of the main menu: its key, its one name in the menu, the heading, the title and the
// breadcrumbs, and the path of its list.
type section struct{ Key, Label, Path string }

// sections are the console's sections in menu order. Only sections that exist are listed.
var sections = []section{{"overview", overview, "/"}, {"datasets", "Data sets", "/datasets"}, {"runs", "Runs", "/runs"}, {"points", "Recovery points", "/points"},
	{"switchovers", "Switchovers", "/switchovers"}}

// namesCluster says whether a section's list always names its cluster in its query: a single cluster's is the fleet
// listing of its one cluster.
func namesCluster(key string) bool { return key == "runs" || key == "points" || key == "switchovers" }

// overview names the console's start page in the main menu, its heading and the title alike.
const overview = "Overview"

// findSection is the section of a key; an unknown key is the overview.
func findSection(key string) section {
	for _, s := range sections {
		if s.Key == key {
			return s
		}
	}
	return sections[0]
}

// viewLabel is a section's name.
func viewLabel(key string) string { return findSection(key).Label }

// viewOf is the section a list's path shows.
func viewOf(path string) string {
	for _, s := range sections {
		if path == s.Path {
			return s.Key
		}
	}
	return "overview"
}

// withQuery adds a query to a path when it has one.
func withQuery(path string, query url.Values) string {
	if len(query) == 0 {
		return path
	}
	return path + "?" + query.Encode()
}

// listHref is a section's list in a scope: the cluster (on a fleet's console only, where the query names it), the
// namespace and further filters, at a fragment when one is given.
func (p place) listHref(key, cluster, namespace string, filters url.Values, fragment string) string {
	query := url.Values{}
	maps.Copy(query, filters)
	if p.Fleet && cluster != "" {
		query.Set("cluster", cluster)
	}
	if namespace != "" {
		query.Set("namespace", namespace)
	}
	href := withQuery(findSection(key).Path, query)
	if fragment != "" {
		href += "#" + fragment
	}
	return href
}

// runsHref is the runs in a scope, of one data set when it names one.
func (p place) runsHref(cluster, namespace, dataset string) string {
	filters := url.Values{}
	if dataset != "" {
		filters.Set("dataset", dataset)
	}
	// the runs always name their cluster: a single cluster's runs are the fleet listing of its one cluster
	return place{Fleet: true}.listHref("runs", cluster, namespace, filters, "")
}

// navLink is one entry of the main menu. Key names its section.
type navLink struct{ Key, Label, Href string }

// scopeOption is one cluster the scope bar offers.
type scopeOption struct {
	Value, Label string
	Selected     bool
}

// frame is what every page has around its content: the main menu in the page's scope with the section the page is or
// belongs to, and the scope bar with the cluster, the namespace and the signed-in person.
type frame struct {
	Links   []navLink
	Current string
	// Action is the list a new scope opens: the page's section's.
	Action string
	// ClusterField is a fleet's cluster select; a single cluster's console shows its cluster as text.
	ClusterField bool
	Clusters     []scopeOption
	Cluster      string
	// UnknownCluster is a cluster the link names that the console does not have: shown, never replaced.
	UnknownCluster bool
	Namespaces     []string
	Namespace      string
	// NamespaceOff is a fleet's namespace select before a cluster is chosen.
	NamespaceOff bool
	// UnknownNamespace is a namespace of a list in which the caller can read no records: the link names it, and the
	// page shows it as such rather than another scope.
	UnknownNamespace bool
	Viewer           viewer
	// RightsHref answers "What may I do?" in the page's cluster and namespace; none before a cluster is chosen.
	RightsHref string
}

// frameOf builds a page's frame. view is the section the page is or belongs to, which a new scope keeps. namespaces are a
// list's namespaces with records the caller can read, nil on an object's page.
func (p place) frameOf(view, cluster, namespace string, namespaces []string, who viewer) frame {
	f := frame{Current: view, Action: findSection(view).Path, ClusterField: p.Fleet, Cluster: cluster, Namespace: namespace, Viewer: who}
	for _, s := range sections {
		f.Links = append(f.Links, navLink{s.Key, s.Label, p.listHref(s.Key, cluster, namespace, nil, "")})
		if namesCluster(s.Key) {
			f.Links[len(f.Links)-1].Href = place{Fleet: true}.listHref(s.Key, cluster, namespace, nil, "")
		}
	}
	if p.Fleet {
		f.Clusters = append(f.Clusters, scopeOption{Label: "All clusters", Selected: cluster == ""})
	}
	for _, name := range p.Clusters {
		f.Clusters = append(f.Clusters, scopeOption{Value: name, Label: name, Selected: name == cluster})
	}
	if cluster != "" && !slices.Contains(p.Clusters, cluster) {
		f.UnknownCluster = true
		f.Clusters = append(f.Clusters, scopeOption{Value: cluster, Label: cluster + " (not in this console)", Selected: true})
	}
	f.UnknownNamespace = namespace != "" && namespaces != nil && !slices.Contains(namespaces, namespace)
	f.Namespaces = namespaces
	if namespace != "" && !slices.Contains(namespaces, namespace) {
		f.Namespaces = slices.Sorted(slices.Values(append(slices.Clone(namespaces), namespace)))
	}
	f.NamespaceOff = p.Fleet && cluster == "" && namespace == ""
	if !f.UnknownCluster && (cluster != "" || !p.Fleet) {
		query := url.Values{}
		if p.Fleet {
			query.Set("cluster", cluster)
		}
		if namespace != "" {
			query.Set("namespace", namespace)
		}
		f.RightsHref = withQuery("/access", query)
	}
	return f
}

// streamHref is the live stream of a page in a scope, from the list versions the page was read at ("" for a cluster the
// console does not have, which has nothing to follow).
func (p place) streamHref(cluster, namespace string, statuses ...*Status) string {
	if cluster != "" && !slices.Contains(p.Clusters, cluster) {
		return ""
	}
	query := url.Values{}
	if p.Fleet && cluster != "" {
		query.Set("cluster", cluster)
	}
	if namespace != "" {
		query.Set("namespace", namespace)
	}
	for _, s := range statuses {
		if s == nil {
			continue
		}
		for _, cursor := range [][2]string{{"backups", s.BackupVersion}, {"datasets", s.DataSetVersion}, {"restores", s.RestoreVersion}} {
			if cursor[1] != "" {
				query.Add("since", s.Cluster+"."+cursor[0]+"."+cursor[1])
			}
		}
	}
	if len(statuses) > 0 {
		query.Set("events", "DataSet") // the lists show the data sets' Events
	}
	return withQuery("/events", query)
}

// deniedView is the access prompt of a cluster's list whose caller may not list its records.
type deniedView struct {
	Frame              frame
	Cluster, Namespace string
	View               string
}

type namespaceSet map[string]bool

func (found namespaceSet) addStatus(s Status) {
	for _, d := range s.DataSets {
		found[d.Namespace] = true
	}
	for i := range s.Backups {
		found[s.Backups[i].Namespace] = true
	}
	for _, r := range s.Restores {
		found[r.Namespace] = true
	}
}

func (found namespaceSet) sorted() []string {
	if found == nil {
		return nil // No inventory was read, so namespace presence is unknown.
	}
	delete(found, "")
	return append([]string{}, slices.Sorted(maps.Keys(found))...)
}

// Namespaces lists the namespaces of the records visible to the caller.
func (d dashboard) Namespaces() []string {
	found := namespaceSet{}
	found.addStatus(d.Status)
	return found.sorted()
}

// Namespaces also includes namespaces known only from the displayed archive inventory.
func (v fleetView) Namespaces() []string {
	var found namespaceSet
	for _, r := range v.Results {
		if r.Status == nil && len(r.Points.Points) == 0 {
			continue
		}
		if found == nil {
			found = namespaceSet{}
		}
		if r.Status != nil {
			found.addStatus(*r.Status)
		}
		for i := range r.Points.Points {
			found[r.Points.Points[i].Namespace] = true
		}
	}
	return found.sorted()
}

func (v fleetView) Restricted() bool {
	for _, r := range v.Results {
		if r.State == "Access denied" {
			return true
		}
	}
	return false
}

// crumb is one step of the breadcrumbs: the kind of the object it names ("Namespace"; none for a section's list or a
// page that names no object), its name and its link.
type crumb struct{ Kind, Label, Href string }

// breadcrumbs lead to an object's page: its section's list, the list in the object's cluster and in its namespace, then
// the objects it belongs to (each with its link) and the page itself. Each step that names an object says its kind, as
// a namespace and a data set in it may share a name. Lists have none: the scope bar says where they are.
func (p place) breadcrumbs(view, cluster, namespace string, trail ...crumb) []crumb {
	link := func(cluster, namespace string) string {
		if namesCluster(view) {
			return place{Fleet: true}.listHref(view, cluster, namespace, nil, "")
		}
		return p.listHref(view, cluster, namespace, nil, "")
	}
	entries := []crumb{{"", viewLabel(view), link("", "")}}
	if cluster != "" {
		entries = append(entries, crumb{"Cluster", cluster, link(cluster, "")})
	}
	if namespace != "" {
		entries = append(entries, crumb{"Namespace", namespace, link(cluster, namespace)})
	}
	entries = append(entries, trail...)
	entries[len(entries)-1].Href = ""
	return entries
}
