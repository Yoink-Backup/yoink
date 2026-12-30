package web

import (
	"cmp"
	"context"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// dataSetHref is a data set's page: /clusters/<cluster>/namespaces/<namespace>/datasets/<name>, on a fleet's console and
// on a single cluster's alike.
func (p place) dataSetHref(cluster, namespace, name string) string {
	return "/clusters/" + cluster + "/namespaces/" + namespace + "/datasets/" + name
}

// Page is the data set's own page.
func (r dataSetRecord) Page() string { return r.Place.dataSetHref(r.Cluster, r.Namespace, r.Name) }

// dataSetTabs are the tabs of a data set's page, in order: its key in the URL (the summary has none) and its name.
var dataSetTabs = [][2]string{{"", "Summary"}, {"points", "Recovery points"}, {"runs", "Runs"}, {"storage", "Storage"}, {"events", "Conditions and events"}}

// pageTab is one tab of a data set's page.
type pageTab struct {
	Label, Href string
	Current     bool
}

// dataSetPage is a data set's page: its state and its summary at a glance, then its backups and restore tests with what
// is due next and why and the tasks it supports (the summary tab), its points, its runs, its storage, or its conditions
// and Events.
type dataSetPage struct {
	Viewer viewer
	Stream string
	Record dataSetRecord
	// Tab is the shown tab's key; UnknownTab a tab the link names that the page does not have, shown as such.
	Tab, UnknownTab string
	Tabs            []pageTab
	// Tier is the data set's tier as the person may read it; nil for an unreadable tier or a data set that is not
	// registered, which the scheduler does not serve.
	Tier *statusview.Tier
	// Runs are the data set's runs, newest first; RunsNotice says why part of them could not be read.
	Runs       []runView
	RunsNotice string
	// PointHrefs maps the visible backups' sealed point IDs to their detail pages.
	PointHrefs map[string]string
	// EventsNote says why no Events are shown.
	EventsNote string
	// Points are the data set's recovery points, newest first, which the Recovery points tab and the restore forms
	// read; PointsNote says why they could not be read.
	Points     []pointView
	PointsNote string
	// Actions are the header's actions; Action the form the URL opens (?do=), UnknownDo an action it names that the page
	// does not have, shown as such.
	Actions   []actionButton
	Action    *actionForm
	UnknownDo string
	// Confirm is the open form of an action of two calls.
	Confirm *confirmForm
	// Restore are the two restores of the data set's points, which the summary explains.
	Restore []restoreChoice
	// ShowAll shows every entry of the page's long lists (?show=all), which otherwise show their newest few.
	ShowAll bool
}

// The newest few a long list shows until the person asks for all of it: the summary's finished restores, and the rows of
// the Runs and Recovery points tabs.
const (
	fewFinished = 3
	fewRows     = 10
)

// newestFew is a list's newest few, or all of it.
func newestFew[T any](items []T, few int, all bool) []T {
	if all || len(items) <= few {
		return items
	}
	return items[:few]
}

// FinishedShown are the finished restores the summary lists, newest first: the newest few, or all of them.
func (v dataSetPage) FinishedShown() []statusview.FinishedRestore {
	finished := v.Record.Finished
	if !v.ShowAll && len(finished) > fewFinished {
		finished = finished[len(finished)-fewFinished:]
	}
	shown := slices.Clone(finished)
	slices.Reverse(shown)
	return shown
}

// RunsShown are the runs the Runs tab lists: the newest few, or all of them.
func (v dataSetPage) RunsShown() []runView { return newestFew(v.Runs, fewRows, v.ShowAll) }

// PointsShown are the points the Recovery points tab lists: the newest few, or all of them.
func (v dataSetPage) PointsShown() []pointView { return newestFew(v.Points, fewRows, v.ShowAll) }

// showMore is the line under a list that shows only part of it: how much it shows and the link to the rest, or back
// to the newest few.
type showMore struct {
	Shown, Total int
	Noun, Href   string
	// All says that the list shows all of it, and Href leads back to the newest few.
	All bool
}

// more is the line under a list of total entries of which few show, at a fragment of the page's tab; nil for a list
// short enough to show whole.
func (v dataSetPage) more(total, few int, noun, fragment string) *showMore {
	if total <= few {
		return nil
	}
	m := &showMore{Shown: few, Total: total, Noun: noun, All: v.ShowAll}
	query := url.Values{}
	if v.Tab != "" {
		query.Set("tab", v.Tab)
	}
	if !v.ShowAll {
		query.Set("show", "all")
	}
	m.Href = withQuery(v.Record.Page(), query) + "#" + fragment
	return m
}

// FinishedMore is the line under the summary's finished restores.
func (v dataSetPage) FinishedMore() *showMore {
	return v.more(len(v.Record.Finished), fewFinished, "finished restores", "finished-restores")
}

// RunsMore is the line under the Runs tab's runs.
func (v dataSetPage) RunsMore() *showMore { return v.more(len(v.Runs), fewRows, "runs", "runs") }

// PointsMore is the line under the Recovery points tab's points.
func (v dataSetPage) PointsMore() *showMore {
	return v.more(len(v.Points), fewRows, "recovery points", "points")
}

// Title is the page's title: its kind and its name.
func (v dataSetPage) Title() string { return "Data set " + v.Record.Name + " · Yoink!" }

// newest is the data set's newest run of a kind, or the newest that runs when running is set.
func (v dataSetPage) newest(kind string, running bool) *runView {
	for i := range v.Runs {
		r := &v.Runs[i]
		if r.Kind == kind && (!running || r.Outcome == statusview.OutcomeRunning) {
			return r
		}
	}
	return nil
}

// LastBackup is the newest backup, the one that runs included.
func (v dataSetPage) LastBackup() *runView { return v.newest(statusview.RunBackup, false) }

// LastTest is the newest restore test.
func (v dataSetPage) LastTest() *runView { return v.newest(statusview.RunTest, false) }

// Running is the run of the data set that runs now: a backup first, then a restore test or restore.
func (v dataSetPage) Running() *runView {
	for _, kind := range []string{statusview.RunBackup, statusview.RunTest, statusview.RunRestore} {
		if r := v.newest(kind, true); r != nil {
			return r
		}
	}
	return nil
}

// RunningBackup is the backup that runs now, which holds back the schedule's next.
func (v dataSetPage) RunningBackup() *runView { return v.newest(statusview.RunBackup, true) }

// nextSlot is the start of the slot after the current one: the coordinator's slots are aligned to midnight UTC of
// 1 January 1970.
func nextSlot(now time.Time, every time.Duration) *meta.Time {
	next := meta.NewTime(now.UTC().Truncate(every).Add(every))
	return &next
}

// NextBackup is when the schedule starts the data set's next backup; nil when none does or the console cannot tell.
func (v dataSetPage) NextBackup() *meta.Time {
	if v.Tier == nil || v.Record.Schedule.OnDemand {
		return nil
	}
	return nextSlot(time.Now(), v.Tier.CaptureEvery)
}

// Every says how often the tier backs up.
func (v dataSetPage) Every() string { return every(v.Tier.CaptureEvery) }

// testRule is a tier's restore-test rule as the summary states it.
type testRule struct {
	Every, Points string
	// Runs says whether the coordinator runs the rule: whether it knows the selection.
	Runs bool
}

// RunRules are the tier's restore-test rules the platform runs, which alone decide when the next restore test is due.
func (v dataSetPage) RunRules() []testRule {
	return slices.DeleteFunc(v.TestRules(), func(r testRule) bool { return !r.Runs })
}

// TestRules are the tier's restore-test rules in words.
func (v dataSetPage) TestRules() []testRule {
	if v.Tier == nil {
		return nil
	}
	var rules []testRule
	for _, rule := range v.Tier.RestoreTests {
		for _, sel := range rule.Select {
			rules = append(rules, testRule{every(rule.Every), selection(sel) + atSite(rule.Site), runnableSelection(sel)})
		}
	}
	return rules
}

// NextTest is when a tier rule tests a restore of the data set next: the soonest next slot of a rule the coordinator
// runs, while the data set has a schedule and a point to test; nil otherwise.
func (v dataSetPage) NextTest() *meta.Time {
	if v.Tier == nil || v.Record.Schedule.OnDemand || v.Record.Procedure.Sealed == nil {
		return nil
	}
	var soonest *meta.Time
	for _, rule := range v.Tier.RestoreTests {
		if slices.ContainsFunc(rule.Select, runnableSelection) {
			if next := nextSlot(time.Now(), rule.Every); soonest == nil || next.Before(soonest) {
				soonest = next
			}
		}
	}
	return soonest
}

// TierWords is the data set's tier as the page names it: "T2".
func (v dataSetPage) TierWords() string { return strings.ToUpper(v.Record.Tier) }

// RunHref is one of the data set's runs' page.
func (v dataSetPage) RunHref(name string) string { return v.Record.RunHref(name) }

// TabHref is a tab of the page.
func (v dataSetPage) TabHref(tab string) string { return v.href(tab, "", "") }

// href is the page at a tab with an action's form open.
func (v dataSetPage) href(tab, do, point string) string {
	query := url.Values{}
	if tab != "" {
		query.Set("tab", tab)
	}
	if do != "" {
		query.Set("do", do)
	}
	if point != "" {
		query.Set("point", point)
	}
	if v.ShowAll {
		query.Set("show", "all") // the person's choice is the page's state, which its tabs and forms keep
	}
	return withQuery(v.Record.Page(), query)
}

// dataSetView is a data set's page whose cluster does not have it or will not let the person read it: the page keeps
// its name.
type dataSetView struct {
	Viewer                   viewer
	Cluster, Namespace, Name string
	List                     string
}

// showDataSet serves a data set's page: /namespaces/<namespace>/datasets/<name> below its cluster.
func showDataSet(page *template.Template, read func(context.Context, string, string) (Status, error), runs runReader, here place,
	who func(context.Context, string) viewer, clients func(string) (kubernetes.Interface, dynamic.Interface, error), jobs Jobs, confirmed *guarded) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		namespace, name := r.PathValue("namespace"), r.PathValue("name")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || !statusview.ValidNamespace(namespace) || len(validation.IsDNS1123Subdomain(name)) != 0 ||
			!onlyOnce(query, "tab", "do", "point", "show") || (query.Has("show") && query.Get("show") != "all") || (query.Has("point") && (!slices.Contains([]string{doTest, doBeside, doPreserve, doRecover}, query.Get("do")) || !pointID.MatchString(query.Get("point")))) {
			writeError(w, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		viewerRead := make(chan viewer, 1)
		go func() { viewerRead <- who(ctx, token) }()
		s, err := read(ctx, token, namespace)
		missing := dataSetView{Cluster: here.Cluster, Namespace: namespace, Name: name, List: here.listHref("datasets", here.Cluster, namespace, nil, "")}
		switch {
		case apierrors.IsUnauthorized(err):
			writeError(w, http.StatusUnauthorized)
		case apierrors.IsForbidden(err):
			missing.Viewer = <-viewerRead
			servePage(w, r, page, "dataset-denied", missing, http.StatusForbidden)
		case err != nil:
			readFailed(w, r, page, here.Cluster, err)
			return
		default:
			v, found := dataSetPageOf(ctx, s, here, name, query.Get("tab"), query.Has("show"), token, runs)
			if found {
				client, dyn, err := clients(token)
				if err != nil {
					clientFailed(w, r, page, here.Cluster, err)
					return
				}
				// the points tab lists them, and a restore's form offers them
				if do := query.Get("do"); v.Tab == "points" || do == doTest || do == doBeside || do == doPreserve || do == doRecover {
					index := readPoints(ctx, dyn, here, here.Cluster, namespace, name)
					v.Points, v.PointsNote = index.Points, index.Notice
				}
				v.actions(ctx, client, jobs, here, s.Backups, query.Get("do"), query.Get("point"))
				v.guardedActions(ctx, client, jobs, confirmed, token, here, query.Get("do"), query.Get("point"))
			}
			if !found {
				missing.Viewer = <-viewerRead
				servePage(w, r, page, "dataset-missing", missing, http.StatusNotFound)
				return
			}
			v.Viewer = <-viewerRead
			servePage(w, r, page, "dataset", v, http.StatusOK)
		}
	}
}

// dataSetPageOf builds the page of the data set name of a namespace's status, or reports that it has none.
func dataSetPageOf(ctx context.Context, s Status, here place, name, tab string, all bool, token string, runs runReader) (dataSetPage, bool) {
	records := newDashboard(s, here).Records()
	i := slices.IndexFunc(records, func(r dataSetRecord) bool { return r.Name == name })
	if i < 0 {
		return dataSetPage{}, false
	}
	v := dataSetPage{Record: records[i], Tab: tab, Stream: here.streamHref(here.Cluster, s.Namespace, &s), ShowAll: all}
	if !slices.ContainsFunc(dataSetTabs, func(t [2]string) bool { return t[0] == tab }) {
		v.UnknownTab, v.Tab = tab, ""
	}
	for _, t := range dataSetTabs {
		v.Tabs = append(v.Tabs, pageTab{t[1], v.TabHref(t[0]), t[0] == tab})
	}
	// the scheduler serves a registered data set only: no other gets a next run, estimated or recorded
	if tier, ok := s.Tiers[v.Record.Tier]; ok && v.Record.Binding.State == "Registered" {
		v.Tier = &tier
	}
	index := runs(ctx, token, s, name)
	for _, r := range index.Runs {
		v.Runs = append(v.Runs, runView{r, here})
	}
	slices.SortStableFunc(v.Runs, func(a, b runView) int { return cmp.Or(b.When().Compare(a.When().Time), cmp.Compare(a.Name, b.Name)) })
	v.Record.RunHrefs = make(map[string]string, len(v.Runs))
	v.PointHrefs = make(map[string]string)
	for _, r := range v.Runs {
		v.Record.RunHrefs[r.Name] = r.Href()
		if href := r.PointHref(); href != "" && r.Point.ID != "" && v.PointHrefs[r.Point.ID] == "" {
			v.PointHrefs[r.Point.ID] = href
		}
	}
	v.RunsNotice = index.Notice
	v.EventsNote = s.EventsNote
	if s.EventsDenied {
		v.EventsNote = "Events need the right to list Events in " + s.Namespace + "; the conditions above carry the same facts."
	}
	return v, true
}

// selectionWords are the selections of restore-test rules the coordinator runs, in words.
var selectionWords = map[string]string{api.SelectLatest: "the newest point", api.SelectOldest: "the oldest kept point", api.SelectRandom: "a random kept point"}

func runnableSelection(sel string) bool { return selectionWords[sel] != "" }

// selection is the points a restore-test rule's selection tests, in words.
func selection(sel string) string {
	if words, ok := selectionWords[sel]; ok {
		return words
	}
	return "the points “" + sel + "” selects"
}

// atSite names, after a selection's words, the site whose copy a restore test reads; nothing for one that names none.
func atSite(site string) string {
	if site == "" {
		return ""
	}
	return " from its copy at site " + site
}

// onlyOnce says whether a query holds no other keys than the given ones, each at most once.
func onlyOnce(query url.Values, keys ...string) bool {
	for key, values := range query {
		if !slices.Contains(keys, key) || len(values) != 1 {
			return false
		}
	}
	return true
}

// actions adds the header's actions with the person's rights, and the form the URL opens.
func (v *dataSetPage) actions(ctx context.Context, client kubernetes.Interface, jobs Jobs, here place, backups []statusview.Run, do, point string) {
	if v.Record.External {
		// someone else's points: the platform captures none, and tests and restores none of them yet
		v.UnknownDo = do
		return
	}
	rights := actionRights(ctx, client, jobs, v.Record.DataSet)
	v.Actions = []actionButton{
		{"Back up now", v.href(v.Tab, doBackup, ""), rights[doBackup].May()},
		{testTitle, v.href(v.Tab, doTest, ""), rights[doTest].May()},
		{besideTitle, v.href(v.Tab, doBeside, ""), rights[doBeside].May()},
	}
	v.Restore = v.restoreChoices(rights, "", "")
	switch do {
	case "":
	case doBackup, doTest, doBeside:
		points := make([]archive.RecoveryPoint, len(v.Points))
		for i, p := range v.Points {
			points[i] = p.RecoveryPoint
		}
		v.Action = v.dataSetAction(do, point, rights, here.Prefix(), backups, points)
	case doPreserve, doRecover:
		// guardedActions opens it
	default:
		v.UnknownDo = do
	}
}
