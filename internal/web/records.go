package web

import (
	"cmp"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// dataSetHealth is what an operator must look at first on a data set: a failed backup or restore test, no backup within
// its tier's cadence and a half, and a run in progress. A data set that reported nothing yet is no problem but not
// healthy either. Rank orders data sets problems first: failed, overdue, running, no results yet, then the healthy ones.
type dataSetHealth struct {
	Failed, Overdue, Running, NoResults bool
	ExternalWarning                     string
	// Unreadable is a data set whose Backups the caller may not read: its health is unknown.
	Unreadable bool
	// LastGood is the newest backup known complete: the data set's sealed point.
	LastGood *metav1.Time
}

// procedureEvidence is what a procedure-bound data set's runs report: its newest Backup, its newest sealed one, its
// newest scheduled restore test, and its tier's cadence.
type procedureEvidence struct {
	Backup, Sealed *statusview.Run
	Drill          *statusview.Restore
	Cadence        time.Duration
	Unreadable     bool
	// Points is non-nil only for a complete, readable Backup inventory with a sealed point.
	Points map[string]bool
}

// procedureEvidences collects every procedure-bound data set's evidence of a status, by namespace/name.
func procedureEvidences(s Status) map[string]procedureEvidence {
	found := map[string]procedureEvidence{}
	for _, set := range s.DataSets {
		found[set.Namespace+"/"+set.Name] = procedureEvidence{Cadence: s.Tiers[set.Tier].CaptureEvery, Unreadable: s.BackupsUnreadable}
	}
	for i := range s.Backups {
		b := &s.Backups[i]
		key := b.Namespace + "/" + b.DataSet
		e, ok := found[key]
		if !ok {
			continue
		}
		if e.Backup == nil || b.When().After(e.Backup.When().Time) {
			e.Backup = b
		}
		if b.Phase == api.RunSucceeded && b.Finished != nil && (e.Sealed == nil || b.Finished.After(e.Sealed.Finished.Time)) {
			e.Sealed = b
		}
		if s.BackupVersion != "" && !s.BackupsUnreadable && b.Phase == api.RunSucceeded && b.Point != nil && b.Point.ID != "" {
			if e.Points == nil {
				e.Points = make(map[string]bool)
			}
			e.Points[b.Point.ID] = true
		}
		found[key] = e
	}
	// Status lists the Restores newest first: the first scheduled one is the newest restore test
	for i := range s.Restores {
		r := &s.Restores[i]
		key := r.Namespace + "/" + r.DataSet
		if e, ok := found[key]; ok && r.Schedule != nil && e.Drill == nil {
			e.Drill = r
			found[key] = e
		}
	}
	return found
}

// Rank is the data set's place in the problems-first order.
func (h dataSetHealth) Rank() int {
	switch {
	case h.Failed:
		return 0
	case h.Overdue:
		return 1
	case h.Running:
		return 2
	case h.NoResults, h.Unreadable:
		return 3
	}
	return 4
}

// Keys names the data set's problems for the health tiles' filters.
func (h dataSetHealth) Keys() string {
	var keys []string
	for key, set := range map[string]bool{"failed": h.Failed, "overdue": h.Overdue, "running": h.Running, "none": h.NoResults} {
		if set {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return strings.Join(keys, " ")
}

// assessHealth judges a data set by its newest Backup and its newest scheduled restore test.
func assessHealth(d statusview.DataSet, e procedureEvidence, now time.Time) dataSetHealth {
	var h dataSetHealth
	if d.External {
		// someone else's points: the platform runs nothing for them, and they need a person exactly when their state
		// takes a colour
		state := externalState(d, now)
		h.Overdue = state.Tone == "warn"
		if h.Overdue {
			h.ExternalWarning = state.Label
		}
		h.NoResults = state.Label == "Not listed yet"
		if d.ExternalPoints != nil {
			h.LastGood = d.ExternalPoints.Newest
		}
		return h
	}
	if b := e.Backup; b != nil {
		h.Failed = b.Phase == api.RunFailed
		h.Running = b.Phase == api.RunRunning || b.Phase == api.RunCaptured || b.Phase == ""
	}
	if r := e.Drill; r != nil {
		h.Failed = h.Failed || r.Outcome.Status == metav1.ConditionFalse
		h.Running = h.Running || (r.Outcome.Status == metav1.ConditionUnknown && !api.RestoreFinished(r.Phase))
	}
	// a quota that refuses the data set's backups is a failure of its protection, whatever its last run was
	h.Failed = h.Failed || (d.Storage != nil && d.Storage.CaptureRefused != "")
	if e.Sealed != nil {
		h.LastGood = e.Sealed.Finished
	}
	h.Unreadable = e.Unreadable
	h.NoResults = e.Backup == nil && e.Drill == nil && !e.Unreadable
	// nothing is late where no schedule starts a backup
	if !e.Unreadable && !d.Schedule.OnDemand {
		h.Overdue = overdue(e.Cadence, h.LastGood, d.Created, now)
	}
	return h
}

// overdue says whether no backup completed within the interval and a half, counted from the data set's creation when
// none ever did. An unknown interval is never overdue.
func overdue(interval time.Duration, lastGood *metav1.Time, created metav1.Time, now time.Time) bool {
	if interval <= 0 {
		return false
	}
	since := created.Time
	if lastGood != nil {
		since = lastGood.Time
	}
	return !since.IsZero() && now.Sub(since) > interval+interval/2
}

// healthCounts are the health tiles: how many data sets have each problem. Controls is the id of the list they filter.
// RunningHref is the overview's: its running tile counts runs, not data sets, and opens them.
type healthCounts struct {
	Failed, Overdue, Running, Total, Protected int
	Controls, RunningHref, ProtectedHref       string
	Other, OtherHref                           string
	// CoverageHref lists the stores without a data set, which no tile counts.
	CoverageHref string
}

// dataSetRecord is one data set of a page, on a cluster's page (with its actions) or on the fleet's (Fleet). Place is where
// its cluster's pages are, which its links open.
type dataSetRecord struct {
	statusview.DataSet
	Cluster       string
	ScopeLabel    string
	Fleet         bool
	Place         place
	Health        dataSetHealth
	LatestRequest recordLink
	// Procedure is a procedure-bound data set's evidence: its runs, restore tests and tier cadence.
	Procedure procedureEvidence
	// Events are the Events on the data set, newest first; EventsNote says why there are none to show.
	Events     []statusview.Event
	EventsNote string
	// RunHrefs are the pages of the data set's runs the cluster still has, by name: its page reads them, so that a
	// finished restore links its run while it exists.
	RunHrefs map[string]string
}

// dataSetRecords are a page's data set table and its health tiles.
type dataSetRecords []dataSetRecord

// NeedAttention are the records with a problem: failed or overdue. A run that runs is activity, no problem.
func (r dataSetRecords) NeedAttention() dataSetRecords {
	return slices.DeleteFunc(slices.Clone(r), func(record dataSetRecord) bool { return record.Health.Rank() >= 2 })
}

// tiles are the health tiles of a view's records: on the overview they filter its attention list, on the data sets the table.
// On the overview the running tile counts the runs that run now and opens them in the Runs (running).
func tiles(records dataSetRecords, view string, running int, runs string) healthCounts {
	counts := countHealth(records)
	counts.Controls = view
	if view == "overview" {
		counts.Controls = "attention"
		// Failed and overdue can overlap. Count protection by the list's own state instead.
		other := make(map[string]int)
		for _, record := range records {
			state := record.State()
			switch state.StatusKey() {
			case "ok":
				counts.Protected++
			case "off":
				other[state.Label]++
			}
		}
		// The off filter includes unreadable backups and externally observed points.
		// Spell out the states present instead of calling all of them missing backups.
		var labels []string
		for label, count := range other {
			labels = append(labels, label+" "+strconv.Itoa(count))
		}
		slices.Sort(labels)
		counts.Other = strings.Join(labels, " · ")
		counts.Running, counts.RunningHref = running, runs
	}
	return counts
}

// runningNow counts the operations of the live activity that run now.
func runningNow(activity []operation) int {
	n := 0
	for _, op := range activity {
		if statusTone(op.Phase) == "run" {
			n++
		}
	}
	return n
}

// heading is a view's heading: its name and how many records it lists, which the overview does not count.
type heading struct{ Label, Count string }

func viewHeading(view string, sets int) heading {
	h := heading{Label: viewLabel(view)}
	if view == "datasets" {
		h.Count = strconv.Itoa(sets) + " data sets"
	}
	return h
}

// stateChip is one state the Data sets list filters by (?status=), with how many data sets are in it.
type stateChip struct {
	Key, Label string
	Count      int
}

// listFilters are the Data sets list's filters: its state chips, and the tiers and kinds its data sets have.
type listFilters struct {
	Chips        []stateChip
	Tiers, Kinds []string
}

// filtersOf are the filters of a list of data sets.
func filtersOf(records dataSetRecords) listFilters {
	f := listFilters{Chips: []stateChip{{"fail", "Failing", 0}, {"late", "Overdue", 0},
		{"ok", "Protected", 0}, {"off", "Other states", 0}, {"running", "Running now", 0}}}
	for _, r := range records {
		for i := range f.Chips {
			if slices.Contains(strings.Fields(r.Statuses()), f.Chips[i].Key) {
				f.Chips[i].Count++
			}
		}
		if tier := strings.ToUpper(r.Tier); tier != "" && !slices.Contains(f.Tiers, tier) {
			f.Tiers = append(f.Tiers, tier)
		}
		if kind := r.KindWords(); !slices.Contains(f.Kinds, kind) {
			f.Kinds = append(f.Kinds, kind)
		}
	}
	slices.Sort(f.Tiers)
	slices.Sort(f.Kinds)
	return f
}

// Filters are the cluster's Data sets list's filters.
func (d dashboard) Filters() listFilters { return filtersOf(d.Records()) }

// Filters are the fleet's Data sets list's filters.
func (v fleetView) Filters() listFilters { return filtersOf(v.Records()) }

// Heading is the cluster's view's heading.
func (d dashboard) Heading() heading { return viewHeading(d.View, len(d.DataSets)) }

// Heading is the fleet's view's heading.
func (v fleetView) Heading() heading {
	if v.View != "datasets" || v.ReportingClusters() == 0 {
		return heading{Label: viewLabel(v.View)}
	}
	var sets int
	for _, result := range v.Results {
		if result.Status != nil {
			sets += len(result.Status.DataSets)
		}
	}
	return viewHeading(v.View, sets)
}

// attention contains data sets with problems and failed restores needing investigation.
type attention struct {
	Sets     dataSetRecords
	Restores []linkedRestore
}

// Both the cluster and fleet supply restores newest first. Only a terminal result displaces
// a previous failure. Keep the original slice intact for the rest of the overview and run history.
func needAttention(restores []linkedRestore) []linkedRestore {
	type scope struct {
		cluster, namespace, dataset, uid, mode, check, point, tier, selection, site string
		rule                                                                        int
	}
	seen := make(map[scope]bool)
	var failures []linkedRestore
	for _, r := range restores {
		failed := statusTone(r.State()) == "fail"
		if !failed && r.Phase != api.Succeeded {
			continue
		}
		key := scope{cluster: r.Cluster, namespace: r.Namespace, dataset: r.DataSet, uid: r.SourceUID, mode: r.Mode}
		switch {
		case r.DataSet == "":
			key.check = r.Name
		case r.ReplacementCheck:
			key.check, key.point = "replacement", r.RequestedPoint
		case r.OlderPoint:
			// a passed test of one older point says nothing of another, or of the newest one
			key.check, key.point = api.CheckOlderPoint, r.RequestedPoint
		case r.Schedule != nil:
			key.check, key.tier, key.selection, key.site, key.rule = "schedule", r.Schedule.Tier, r.Schedule.Select, r.Schedule.Site, r.Schedule.Rule
		case r.ChangeTest != nil:
			key.check = "change"
		case r.Mode != api.ModeDrill:
			// A separate recovery request can have a different destination or operator intent.
			key.check = r.Name
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if failed {
			failures = append(failures, r)
		}
	}
	return failures
}

// A failed scheduled test is already shown on its dataset's attention card. Keep independent
// failures, including a historical point that failed to restore, visible alongside it.
func currentAttention(records dataSetRecords, restores []linkedRestore) attention {
	sets := records.NeedAttention()
	type run struct{ cluster, namespace, name string }
	listed := make(map[run]bool)
	for _, set := range sets {
		if drill := set.Procedure.Drill; drill != nil && drill.Phase == api.Failed && set.AttentionState().RunName == drill.Name {
			listed[run{set.Cluster, drill.Namespace, drill.Name}] = true
		}
	}
	// A replacement tests a particular retained Backup. Keep its failure in Runs
	// but stop asking for action once the coordinator no longer has that point.
	type source struct{ cluster, namespace, name, uid string }
	points := make(map[source]map[string]bool)
	for _, set := range records {
		if !set.External && set.UID != "" && set.Procedure.Points != nil {
			points[source{set.Cluster, set.Namespace, set.Name, set.UID}] = set.Procedure.Points
		}
	}
	failures := needAttention(restores)
	failures = slices.DeleteFunc(failures, func(r linkedRestore) bool {
		if r.ReplacementCheck && r.Mode == api.ModeDrill && r.RequestedPoint != "" {
			held := points[source{r.Cluster, r.Namespace, r.DataSet, r.SourceUID}]
			if held != nil && !held[r.RequestedPoint] {
				return true
			}
		}
		return listed[run{r.Cluster, r.Namespace, r.Name}]
	})
	return attention{sets, failures}
}

// LocationLabel names a record's namespace when the single-cluster page spans namespaces.
func (d dashboard) LocationLabel(_, namespace string) string {
	if namespace == d.Namespace {
		return ""
	}
	return namespace
}

// Records are the cluster page's data sets, problems first, with each one's actions.
func (d dashboard) Records() dataSetRecords {
	now := time.Now()
	evidence := procedureEvidences(d.Status)
	records := make(dataSetRecords, 0, len(d.DataSets))
	for _, set := range d.DataSets {
		key := set.Namespace + "/" + set.Name
		records = append(records, dataSetRecord{DataSet: set, Cluster: d.Cluster, Health: assessHealth(set, evidence[key], now), Procedure: evidence[key],
			Place: d.Place, ScopeLabel: d.LocationLabel(d.Cluster, set.Namespace),
			LatestRequest: d.LatestRequest[key],
			Events:        d.DataSetEvents[key], EventsNote: d.EventsNote})
	}
	sortRecords(records)
	return records
}

func (p place) overviewTiles(records dataSetRecords, view, cluster, namespace string, running int) healthCounts {
	counts := tiles(records, view, running, p.listHref("runs", cluster, namespace, url.Values{"outcome": {"running"}}, ""))
	counts.ProtectedHref = p.listHref("datasets", cluster, namespace, url.Values{"status": {"ok"}}, "")
	counts.OtherHref = p.listHref("datasets", cluster, namespace, url.Values{"status": {"off"}}, "")
	counts.CoverageHref = p.listHref("coverage", cluster, namespace, nil, "")
	return counts
}

// Tiles are the health tiles of the cluster's view.
func (d dashboard) Tiles() healthCounts {
	return d.Place.overviewTiles(d.Records(), d.View, d.Cluster, d.Namespace, runningNow(d.Activity))
}

// Attention is what the cluster's overview lists.
func (d dashboard) Attention() attention {
	restores := make([]linkedRestore, 0, len(d.Restores))
	for _, r := range d.Restores {
		restores = append(restores, linkedRestore{r, d.Cluster, d.Place.runHref(d.Cluster, r.Namespace, r.Name), false})
	}
	return currentAttention(d.Records(), restores)
}

// Records are the data sets of every available cluster in the fleet's scope, problems first, each linked to its row on
// its cluster's page.
func (v fleetView) Records() dataSetRecords {
	now := time.Now()
	var records dataSetRecords
	for _, result := range v.Results {
		if result.Status == nil {
			continue
		}
		evidence := procedureEvidences(*result.Status)
		for _, set := range result.Status.DataSets {
			key := set.Namespace + "/" + set.Name
			records = append(records, dataSetRecord{DataSet: set, Cluster: result.Cluster, Fleet: true, Place: v.place(result.Cluster),
				ScopeLabel: v.LocationLabel(result.Cluster, set.Namespace),
				Events:     result.Status.DataSetEvents[key], EventsNote: result.Status.EventsNote,
				Health: assessHealth(set, evidence[key], now), Procedure: evidence[key]})
		}
	}
	sortRecords(records)
	return records
}

// linkedRestore is a restore request of a page, linked to its run's page. Fleet marks one of the
// fleet's pages, which name its cluster.
type linkedRestore struct {
	statusview.Restore
	Cluster, Link string
	Fleet         bool
}

// State is the phase the restore shows.
func (r linkedRestore) State() string { return restorePhase(r.Restore) }

// attentionRun identifies the failed run and the evidence for its time. A successful
// step's finish and the request's creation are never treated as the failure time.
type attentionRun struct {
	runView
	Link     string
	At       *metav1.Time
	StepTime bool
}

func failedRun(run runView, link string, at *metav1.Time) attentionRun {
	f := attentionRun{runView: run, Link: link, At: at}
	if at.IsZero() {
		if step := run.FailedStep(); step != nil && !step.Finished.IsZero() {
			f.StepTime, f.At = true, step.Finished
		}
	}
	return f
}

// Inspect names the run that the operator can investigate.
func (r attentionRun) Inspect() string { return "Inspect " + strings.ToLower(r.KindLabel()) }

// Failure is the independent restore's failure, linked to its own record.
func (r linkedRestore) Failure() attentionRun {
	return failedRun(runView{Run: r.Run(r.Cluster)}, r.Link, r.FailedAt)
}

// Failure is the run responsible for this data set's attention badge, if any.
func (r dataSetRecord) Failure() *attentionRun {
	name := r.AttentionState().RunName
	if name == "" {
		return nil
	}
	if b := r.LastBackupRun(); b != nil && b.Name == name && b.Phase == api.RunFailed {
		run := failedRun(*b, r.RunHref(name), b.Finished)
		return &run
	}
	if test := r.LastTestRun(); test != nil && test.Name == name {
		run := failedRun(*test, r.RunHref(name), r.Procedure.Drill.FailedAt)
		return &run
	}
	return nil
}

// restores are the retained restore requests of every available cluster in the fleet's scope, newest first.
func (v fleetView) restores() []linkedRestore {
	var restores []linkedRestore
	for _, result := range v.Results {
		if result.Status == nil {
			continue
		}
		for _, r := range result.Status.Restores {
			link := v.place(result.Cluster).runHref(result.Cluster, r.Namespace, r.Name)
			restores = append(restores, linkedRestore{r, result.Cluster, link, true})
		}
	}
	slices.SortStableFunc(restores, func(a, b linkedRestore) int { return b.Created.Compare(a.Created.Time) })
	return restores
}

// Tiles are the health tiles of the fleet's view.
func (v fleetView) Tiles() healthCounts {
	running := 0
	for _, r := range v.Results {
		running += runningNow(r.Activity)
	}
	return place{Fleet: true}.overviewTiles(v.Records(), v.View, v.Selected, v.Namespace, running)
}

// Attention is what the fleet's overview lists.
func (v fleetView) Attention() attention {
	return currentAttention(v.Records(), v.restores())
}

// stepProgress is "n of m" steps of a restore that succeeded, or empty before it reports any.
func stepProgress(steps []statusview.Step) string {
	if len(steps) == 0 {
		return ""
	}
	done := 0
	for _, step := range steps {
		if step.State == api.Succeeded {
			done++
		}
	}
	return strconv.Itoa(done) + " of " + strconv.Itoa(len(steps))
}

// place is where a cluster's pages of the fleet are.
func (v fleetView) place(cluster string) place {
	return place{Fleet: true, Clusters: v.Clusters, Cluster: cluster}
}

// RunHref is the page of one of the data set's runs.
func (r dataSetRecord) RunHref(name string) string {
	return r.Place.runHref(r.Cluster, r.Namespace, name)
}

// sortRecords puts problems first, then orders by cluster, namespace and name.
func sortRecords(records dataSetRecords) {
	slices.SortStableFunc(records, func(a, b dataSetRecord) int {
		return cmp.Or(cmp.Compare(a.Health.Rank(), b.Health.Rank()), cmp.Compare(a.Cluster, b.Cluster),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
}

func countHealth(records []dataSetRecord) healthCounts {
	c := healthCounts{Total: len(records)}
	for _, r := range records {
		for _, tally := range []struct {
			set   bool
			count *int
		}{{r.Health.Failed, &c.Failed}, {r.Health.Overdue, &c.Overdue}, {r.Health.Running, &c.Running}} {
			if tally.set {
				*tally.count++
			}
		}
	}
	return c
}

// age is when t was or will be, in words that change at most once a minute, the way people say it: "less than a minute
// ago", "1 minute ago", "3 hours ago", "yesterday" (by the UTC calendar), "in 2 days", and from a week on its date, "27 Nov 2026". It never
// counts seconds, so that a page shows no ticking numbers; the time's title holds the exact instant. live.js says the
// same with Intl.RelativeTimeFormat, testdata/relative-times.json holds the cases both agree on.
func age(t *metav1.Time, now time.Time) string {
	words, _ := ageWords(t, now)
	return words
}

// dated says whether age says t by its date, a week or more away: a page then shows no second date beside it.
func dated(t *metav1.Time, now time.Time) bool {
	_, date := ageWords(t, now)
	return date
}

// ageWords is age, and whether it is a date.
func ageWords(t *metav1.Time, now time.Time) (string, bool) {
	if t == nil || t.IsZero() {
		return "", false
	}
	d := now.Sub(t.Time)
	future := d < 0
	if future {
		d = -d
	}
	say := func(n int, unit string) string {
		words := strconv.Itoa(n) + " " + unit
		if n != 1 {
			words += "s"
		}
		if future {
			return "in " + words
		}
		return words + " ago"
	}
	switch {
	case d < time.Minute:
		if future {
			return "in less than a minute", false
		}
		return "less than a minute ago", false
	case d < time.Hour:
		return say(int(d/time.Minute), "minute"), false
	case d < 24*time.Hour:
		return say(int(d/time.Hour), "hour"), false
	}
	// a day or more away, days count by the UTC calendar every date of the console is in
	day := func(at time.Time) int64 {
		y, m, d := at.UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Unix() / 86400
	}
	days := day(now) - day(t.Time)
	if future {
		days = -days
	}
	switch {
	case days == 1 && future:
		return "tomorrow", false
	case days == 1:
		return "yesterday", false
	case days < 7:
		return say(int(days), "day"), false
	}
	return t.UTC().Format("2 Jan 2006"), true
}

// elapsed is how long ago t was as a span, in the words of age: "less than a minute", "3 hours", "2 days".
func elapsed(t *metav1.Time, now time.Time) string {
	d := max(now.Sub(t.Time), 0)
	plural := func(n time.Duration, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return strconv.Itoa(int(n)) + " " + unit + "s"
	}
	switch {
	case d < time.Minute:
		return "less than a minute"
	case d < time.Hour:
		return plural(d/time.Minute, "minute")
	case d < 24*time.Hour:
		return plural(d/time.Hour, "hour")
	}
	return plural(d/(24*time.Hour), "day")
}

// duration is a span in the console's words: "45 s", "3 min 20 s" (under ten minutes), "24 min", "5 h 10 min", "2 d 8 h".
func duration(d time.Duration) string {
	s := int((d + time.Second/2) / time.Second)
	m, h := s/60, s/3600
	switch {
	case s < 60:
		return strconv.Itoa(s) + " s"
	case m < 10 && s%60 != 0:
		return strconv.Itoa(m) + " min " + strconv.Itoa(s%60) + " s"
	case m < 60:
		return strconv.Itoa(m) + " min"
	case h < 48 && m%60 != 0:
		return strconv.Itoa(h) + " h " + strconv.Itoa(m%60) + " min"
	case h < 48:
		return strconv.Itoa(h) + " h"
	case h%24 != 0:
		return strconv.Itoa(h/24) + " d " + strconv.Itoa(h%24) + " h"
	}
	return strconv.Itoa(h/24) + " d"
}

// every is how often something happens, in the console's words: "every hour", "every 4 hours", "every 30 minutes",
// "every day". A Go duration ("4h0m0s") is no word people read.
func every(d time.Duration) string {
	for _, unit := range []struct {
		size        time.Duration
		one, plural string
	}{{24 * time.Hour, "day", "days"}, {time.Hour, "hour", "hours"}, {time.Minute, "minute", "minutes"}} {
		if d >= unit.size && d%unit.size == 0 {
			if n := d / unit.size; n > 1 {
				return "every " + strconv.Itoa(int(n)) + " " + unit.plural
			}
			return "every " + unit.one
		}
	}
	return "every " + duration(d)
}

// everyOf is every for a Go duration's or a tier cadence's text, as a status reports it; text that is neither stays as it
// is.
func everyOf(text string) string {
	d, err := time.ParseDuration(text)
	if err != nil {
		// a tier's cadence may count in days ("7d")
		d, err = api.ParseCadence(text)
	}
	if err != nil || d <= 0 {
		return text
	}
	return every(d)
}
