package web

import (
	"cmp"
	"context"
	"maps"
	"net/url"
	"slices"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// runIndex is one cluster's runs for the Runs list: its Backups and Restores. Notice says why part of them could not be
// read.
type runIndex struct {
	Runs      []statusview.Run
	Histories []archiveHistory
	Notice    string
}
type archiveHistory struct{ Namespace, DataSet, URL string }

type runReader func(context.Context, string, Status, string) runIndex

// readRuns lists a cluster's runs as far as the caller may read them, of one data set when dataset names one.
func readRuns(ctx context.Context, client kubernetes.Interface, s Status, dataset string) runIndex {
	index := runIndex{}
	if s.BackupsUnreadable {
		index.Notice = "Backup runs could not be listed."
	}
	for _, b := range s.Backups {
		if dataset == "" || b.DataSet == dataset {
			index.Runs = append(index.Runs, b)
		}
	}
	for _, r := range s.Restores {
		if dataset == "" || r.DataSet == dataset {
			index.Runs = append(index.Runs, r.Run(s.Cluster))
		}
	}
	return index
}

// runFilter is the Runs list's filters, as its URL has them. Unknown lists the values the page does not know, which it
// reports instead of replacing them.
type runFilter struct {
	Kind, Outcome, By, From, To, Sort string
	Unknown                           []string
}

// runChoices are the values each filter knows, in the order its select offers them.
var runChoices = map[string][][2]string{
	"kind":    {{"", "Every kind"}, {statusview.RunBackup, "Backup"}, {statusview.RunTest, "Restore test"}, {statusview.RunRestore, "Restore"}},
	"outcome": {{"", "Any outcome"}, {statusview.OutcomeRunning, "Running"}, {statusview.OutcomeFailed, "Failed"}, {statusview.OutcomeSucceeded, "Succeeded"}, {statusview.OutcomeWaiting, "Waiting"}, {statusview.OutcomeSubjectNotReady, "Subject not ready"}, {statusview.OutcomeStopped, "Stopped"}},
	"by":      {{"", "Anything"}, {"schedule", "The schedule, a tier rule or a change test"}, {"person", "A person"}},
	"sort":    {{"", "Newest first"}, {"oldest", "Oldest first"}, {"problems", "Problems first"}},
}

// parseRunFilter reads the filters of a Runs URL.
func parseRunFilter(query url.Values) runFilter {
	f := runFilter{}
	for key, field := range map[string]*string{"kind": &f.Kind, "outcome": &f.Outcome, "by": &f.By, "sort": &f.Sort} {
		value := query.Get(key)
		if value != "" && !slices.ContainsFunc(runChoices[key], func(c [2]string) bool { return c[0] == value }) {
			f.Unknown = append(f.Unknown, "the "+key+" “"+value+"”")
			value = ""
		}
		*field = value
	}
	for key, field := range map[string]*string{"from": &f.From, "to": &f.To} {
		value := query.Get(key)
		if _, err := time.Parse(time.DateOnly, value); value != "" && err != nil {
			f.Unknown = append(f.Unknown, "the date “"+value+"”")
			value = ""
		}
		*field = value
	}
	slices.Sort(f.Unknown)
	return f
}

// Choices are a filter's options with the chosen one marked; an unknown value the URL names stays chosen, as such.
func (f runFilter) Choices(key string, query url.Values) []scopeOption {
	chosen := query.Get(key)
	var options []scopeOption
	for _, c := range runChoices[key] {
		options = append(options, scopeOption{Value: c[0], Label: c[1], Selected: c[0] == chosen})
	}
	if !slices.ContainsFunc(options, func(o scopeOption) bool { return o.Selected }) {
		options = append(options, scopeOption{Value: chosen, Label: chosen + " (unknown)", Selected: true})
	}
	return options
}

func (f runFilter) matches(r statusview.Run) bool {
	day := r.When().UTC().Format(time.DateOnly)
	return (f.Kind == "" || r.Kind == f.Kind) && (f.Outcome == "" || r.Outcome == f.Outcome) &&
		(f.By == "" || (f.By == "person" && r.Trigger.By == "person") || (f.By == "schedule" && (r.Trigger.By == "schedule" || r.Trigger.By == "rule" || r.Trigger.By == "change"))) &&
		(f.From == "" || day >= f.From) && (f.To == "" || day <= f.To)
}

// runRank puts failures and missed backups ahead of active, waiting and finished runs.
func runRank(r statusview.Run) int {
	order := []string{statusview.OutcomeFailed, statusview.OutcomeSubjectNotReady, statusview.OutcomeRunning, statusview.OutcomeWaiting, statusview.OutcomeStopped, statusview.OutcomeSucceeded}
	if rank := slices.Index(order, r.Outcome); rank >= 0 {
		return rank
	}
	return len(order)
}

type listedRun struct {
	runView
	HasDataSet bool
}

// RunList is the Runs list: the runs of every available cluster in scope that match the filters, in the chosen order.
func (v fleetView) RunList() []listedRun {
	var all []listedRun
	for _, result := range v.Results {
		if result.Status == nil {
			continue
		}
		sets := make(map[string]bool, len(result.Status.DataSets))
		for _, set := range result.Status.DataSets {
			sets[set.Namespace+"/"+set.Name] = true
		}
		for _, r := range result.Runs.Runs {
			if v.RunFilter.matches(r) {
				all = append(all, listedRun{runView{r, v.place(r.Cluster)}, sets[r.Namespace+"/"+r.DataSet]})
			}
		}
	}
	slices.SortStableFunc(all, func(a, b listedRun) int {
		order := b.When().Compare(a.When().Time)
		if v.RunFilter.Sort == "oldest" {
			order = -order
		}
		if v.RunFilter.Sort == "problems" {
			order = cmp.Or(cmp.Compare(runRank(a.Run), runRank(b.Run)), order)
		}
		return cmp.Or(order, cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return all
}

// RunFilterLabels describes the applied restrictions and order when the filter controls are collapsed.
func (v fleetView) RunFilterLabels() []string {
	var labels []string
	addChoice := func(key, value string) {
		if value == "" {
			return
		}
		for _, choice := range runChoices[key] {
			if choice[0] == value {
				labels = append(labels, choice[1])
				return
			}
		}
	}
	f := v.RunFilter
	if v.DataSet != "" {
		labels = append(labels, "Data set: "+v.DataSet)
	}
	addChoice("kind", f.Kind)
	addChoice("outcome", f.Outcome)
	addChoice("by", f.By)
	if f.From != "" {
		labels = append(labels, "From "+f.From+" UTC")
	}
	if f.To != "" {
		labels = append(labels, "To "+f.To+" UTC")
	}
	addChoice("sort", f.Sort)
	return labels
}

// RunsWithoutDataSet links to the current run list with just the data set restriction removed.
func (v fleetView) RunsWithoutDataSet() string {
	filters := maps.Clone(v.Query)
	filters.Del("dataset")
	return place{Fleet: true}.listHref("runs", v.Selected, v.Namespace, filters, "")
}

// RunsWithoutFilters links to every run in the current cluster and namespace, in the chosen order.
func (v fleetView) RunsWithoutFilters() string {
	query := url.Values{}
	if v.RunFilter.Sort != "" {
		query.Set("sort", v.RunFilter.Sort)
	}
	return place{Fleet: true}.listHref("runs", v.Selected, v.Namespace, query, "")
}

// Filtering says whether any filter of the Runs list is chosen.
func (v fleetView) Filtering() bool {
	f := v.RunFilter
	return f.Kind != "" || f.Outcome != "" || f.By != "" || f.From != "" || f.To != "" || v.DataSet != ""
}
