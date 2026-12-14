package web

import (
	"cmp"
	"context"
	"errors"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// switchoverHref is a switchover's page: /clusters/<cluster>/switchovers/<name>, in the cluster whose record it is.
func switchoverHref(cluster, name string) string {
	return "/clusters/" + cluster + "/switchovers/" + name
}

// switchoverView is a Switchover record as the console shows it, in the cluster it was read from: the run's target, its
// source, or both when the console lists a copy of each (Copies).
type switchoverView struct {
	v1alpha2.Switchover
	Cluster string
	Place   place
	// TakenPoints preserves each recorded ID and the result of looking it up in the target cluster.
	TakenPoints []takenPoint
	// Copies are the clusters of a list that hold a copy of the run's record, the shown one among them; none on a
	// switchover's page, which shows the copy of its cluster.
	Copies []heldCopy
}

// heldCopy is a cluster that holds a copy of a run's record, and which of the run's clusters it is there (source or
// target; "" in a record of an older program, which wrote only into the target).
type heldCopy struct{ Cluster, Where string }

// switchoverSilentAfter is how long a run's record may go unwritten while it says Running before the console says its
// command may have ended: the run writes it at least every 30 seconds while a command goes on.
const switchoverSilentAfter = 2 * time.Minute

// Href is the switchover's page.
func (s switchoverView) Href() string { return switchoverHref(s.Cluster, s.Name) }

// Location says which clusters hold the record when that is not only the run's target: "record in cluster <c>, the
// source", or "records in clusters <a> (source) and <b> (target)" for a run the list shows from both.
func (s switchoverView) Location() string {
	copies := s.Copies
	if len(copies) == 0 {
		copies = []heldCopy{{s.Cluster, s.Spec.RecordedIn}}
	}
	if len(copies) == 1 {
		c := copies[0]
		switch {
		case c.Cluster == s.Spec.Target && c.Where != "source":
			return ""
		case c.Where != "":
			return "record in cluster " + c.Cluster + ", the " + c.Where
		}
		return "record in cluster " + c.Cluster
	}
	names := make([]string, 0, len(copies))
	for _, c := range copies {
		name := c.Cluster
		if c.Where != "" {
			name += " (" + c.Where + ")"
		}
		names = append(names, name)
	}
	return "records in clusters " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// Running tells a run whose record says it goes on: it neither ended nor stopped.
func (s switchoverView) Running() bool { return s.Spec.Outcome == api.Running && s.Spec.Ended == nil }

// Silent tells a running run whose record its run has not written for switchoverSilentAfter: its command may have
// ended without a word, such as a killed program or a workstation that went away.
func (s switchoverView) Silent() bool {
	return s.Running() && s.Spec.Updated != nil && time.Since(s.Spec.Updated.Time) > switchoverSilentAfter
}

// Current is the step a running run is at; nil when the run does not run or its record names no step.
func (s switchoverView) Current() *switchoverStep {
	if !s.Running() {
		return nil
	}
	for _, p := range s.Phases() {
		for _, step := range p.Steps {
			if step.Phase+"."+step.Name == s.Spec.Step || (s.Spec.Step == "" && step.State == api.Running) {
				return &step
			}
		}
	}
	return nil
}

// Started is when the run started, or when its record was written where it records no start.
func (s switchoverView) Started() *metav1.Time {
	t := statusview.SwitchoverStarted(s.Switchover)
	if t.IsZero() {
		return nil
	}
	return &t
}

// Updated is when the run wrote the record; nil in a record of an older program, which wrote it once at the end.
func (s switchoverView) Updated() *metav1.Time { return s.Spec.Updated }

// Took is how long the run took, from its start to its end; "" while either is not recorded.
func (s switchoverView) Took() string {
	if s.Spec.Started == nil || s.Spec.Ended == nil {
		return ""
	}
	return duration(s.Spec.Ended.Sub(s.Spec.Started.Time))
}

// Tone is the outcome's pill: a run that succeeded or retired its source is ok, one rolled back or interrupted a warning;
// a step the rollback undid says nothing of its own (statusTone).
func (s switchoverView) Tone() string { return statusTone(s.Spec.Outcome) }

// Word is the outcome in words.
func (s switchoverView) Word() string { return statusWord(s.Spec.Outcome) }

// ModeWords says what the run's mode means.
func (s switchoverView) ModeWords() string {
	switch s.Spec.Mode {
	case "fresh":
		return "the target is a cluster of its own; the source keeps running untouched"
	case "adopt":
		return "the target took over the source's objects and external resources"
	}
	return ""
}

// switchoverStep is one step of a switchover's phase, with the phase it belongs to.
type switchoverStep struct {
	v1alpha2.SwitchoverStepRecord
	Phase string
}

// ID is the step's anchor on its switchover's page, as the run names it: step-<phase>.<step>.
func (s switchoverStep) ID() string { return "step-" + s.Phase + "." + s.Name }

// Tone is the step's badge.
func (s switchoverStep) Tone() string { return statusTone(s.State) }

// Word is the step's state in words.
func (s switchoverStep) Word() string { return statusWord(s.State) }

// Means says what a state that is neither a success nor a failure means for the step; "" for those two, which their
// words and the run's message say.
func (s switchoverStep) Means() string {
	switch s.State {
	case "Skipped":
		return "Skipped: the step's condition did not hold, so the run left it out."
	case "Undone":
		return "Undone: the step ran, and the rollback took it back through its action's undo."
	case "Pending", "":
		return "Pending: the run did not reach this step."
	}
	return ""
}

// OutputNames are the step's plain outputs by name, in order.
func (s switchoverStep) OutputNames() []string {
	names := make([]string, 0, len(s.Outputs))
	for name := range s.Outputs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Output is one of the step's plain outputs.
func (s switchoverStep) Output(name string) string { return string(s.Outputs[name]) }

// Running tells a step that runs now: the run's record says so and its latest attempt has not ended.
func (s switchoverStep) Running() bool { return s.State == api.Running && s.Ended == nil }

// Took is how long the step's latest attempt took; "" while it runs or its record has no times.
func (s switchoverStep) Took() string {
	if s.Started == nil || s.Ended == nil {
		return ""
	}
	return duration(s.Ended.Sub(s.Started.Time))
}

// Allowed is how long the step may run; "" for a step without a timeout.
func (s switchoverStep) Allowed() string {
	if s.Timeout == nil || s.Timeout.Duration <= 0 {
		return ""
	}
	return duration(s.Timeout.Duration)
}

// confirmationPoint says when a confirmation was given, in words.
func confirmationPoint(point string) string {
	switch point {
	case "before":
		return "before the step ran"
	case "after":
		return "after the step ran"
	case "step":
		return "as the step itself"
	}
	return point
}

// switchoverPhase is one phase of a switchover's run with its steps.
type switchoverPhase struct {
	Name, State string
	Steps       []switchoverStep
}

// Tone is the phase's badge.
func (p switchoverPhase) Tone() string { return statusTone(p.State) }

// Word is the phase's state in words.
func (p switchoverPhase) Word() string { return statusWord(p.State) }

// undoneState is the state a phase shows: the run records a phase as succeeded once its steps did, also when its
// rollback took them back afterwards. Such a phase left nothing behind: it shows "Undone" when the rollback took back
// every step that ran, and "RolledBack" when it took back some of them.
func undoneState(p v1alpha2.SwitchoverPhaseRecord) string {
	if p.State != api.Succeeded {
		return p.State
	}
	undone, kept := 0, 0
	for _, step := range p.Steps {
		switch step.State {
		case "Undone":
			undone++
		case api.Succeeded:
			kept++
		}
	}
	switch {
	case undone == 0:
		return p.State
	case kept == 0:
		return "Undone"
	}
	return "RolledBack"
}

// Phases are the run's phases as they ran, each step with its phase.
func (s switchoverView) Phases() []switchoverPhase {
	phases := make([]switchoverPhase, 0, len(s.Spec.Phases))
	for _, p := range s.Spec.Phases {
		phase := switchoverPhase{Name: p.Name, State: undoneState(p)}
		for _, step := range p.Steps {
			phase.Steps = append(phase.Steps, switchoverStep{step, p.Name})
		}
		phases = append(phases, phase)
	}
	return phases
}

// Failures are the steps that failed, in the order they ran.
func (s switchoverView) Failures() []switchoverStep {
	var failed []switchoverStep
	for _, p := range s.Phases() {
		for _, step := range p.Steps {
			if step.State == api.Failed {
				failed = append(failed, step)
			}
		}
	}
	return failed
}

// takenPoint is a recorded point and either its current link or the reason it is unlinked.
type takenPoint struct {
	DataSet, ID, Href, Notice string
}

func (s switchoverView) lookupPoint(ctx context.Context, client dynamic.Interface, dataSet string) takenPoint {
	id := s.Spec.Points[dataSet]
	point := takenPoint{DataSet: dataSet, ID: id}
	namespace, name, ok := strings.Cut(dataSet, "/")
	if !ok || namespace == "" || name == "" || id == "" {
		point.Notice = "The record lacks a data set or point ID for this lookup."
		return point
	}
	listed, err := statusview.ReadRecoveryPoints(ctx, client, namespace, name)
	if err != nil {
		point.Notice = pointListNotice(err, namespace)
		return point
	}
	for _, p := range listed {
		if p.Spec.ID == id {
			point.Href = s.Place.dataSetHref(s.Cluster, namespace, name) + "/points/" + p.Spec.Run
			return point
		}
	}
	point.Notice = "no longer listed in this cluster"
	return point
}

// Terminal is the kubectl command that shows the record.
func (s switchoverView) Terminal() string {
	return s.Place.kubectlStart() + " get switchover " + s.Name + " -o yaml"
}

// switchoversNotice says why a cluster's Switchovers cannot be shown: the person's right, a cluster that does not serve
// the kind, or one that does not answer.
func switchoversNotice(err error, verb string) string {
	switch {
	case apierrors.IsForbidden(err):
		return "Switchovers need the right to " + verb + " switchovers (" + api.Group + "). Ask the platform admins for access."
	case apierrors.IsUnauthorized(err):
		return "The Kubernetes API did not accept your sign-in."
	case apierrors.IsNotFound(err):
		return "The Kubernetes API does not serve the Switchover kind. The installed Yoink! version predates switchover records."
	}
	return "The Kubernetes API does not answer, so switchovers cannot be shown now."
}

// switchoverResult is one cluster's switchovers in a list, or why they cannot be shown.
type switchoverResult struct {
	Cluster string
	Items   []switchoverView
	Notice  string
}

// switchoverList is the Switchovers list: every switchover record of the clusters in scope, newest first.
type switchoverList struct {
	Viewer    viewer
	Selected  string
	Namespace string
	Results   []switchoverResult
	// Stream is the page's live stream, which follows the Switchover records of the clusters in scope.
	Stream string
}

// ListNotices names all clusters affected by each problem listing switchovers.
func (l switchoverList) ListNotices() []listNotice {
	return groupListNotices(l.Results, func(r switchoverResult) (string, string, bool) {
		return r.Cluster, r.Notice, true
	})
}

// Switchovers are the listed runs of every cluster in scope, newest first: a run whose source and target both hold a
// copy of its record once, as the copy its run wrote last says, with the clusters that hold one.
func (l switchoverList) Switchovers() []switchoverView {
	var all []switchoverView
	index := map[string]int{}
	for _, r := range l.Results {
		for _, s := range r.Items {
			held := heldCopy{s.Cluster, s.Spec.RecordedIn}
			run := cmp.Or(s.Spec.RunID, s.Name)
			i, seen := index[run]
			if !seen {
				s.Copies = []heldCopy{held}
				index[run] = len(all)
				all = append(all, s)
				continue
			}
			copies := append(all[i].Copies, held)
			if updatedAt(s.Switchover).After(updatedAt(all[i].Switchover)) {
				all[i] = s
			}
			slices.SortStableFunc(copies, func(a, b heldCopy) int { return cmp.Compare(a.Where, b.Where) })
			all[i].Copies = copies
		}
	}
	slices.SortStableFunc(all, func(a, b switchoverView) int {
		return statusview.SwitchoverStarted(b.Switchover).Compare(statusview.SwitchoverStarted(a.Switchover).Time)
	})
	return all
}

// updatedAt is when a copy of a record was written: its update, or its creation in a record without one.
func updatedAt(s v1alpha2.Switchover) time.Time {
	if s.Spec.Updated != nil {
		return s.Spec.Updated.Time
	}
	return s.CreationTimestamp.Time
}

// switchoverStream is the live stream of a Switchovers page in a cluster ("" for every cluster of the place), which
// follows the Switchover records their runs write while they run.
func (p place) switchoverStream(cluster string) string {
	href := p.streamHref(cluster, "")
	if href == "" {
		return ""
	}
	path, raw, _ := strings.Cut(href, "?")
	query, _ := url.ParseQuery(raw)
	query.Set("follow", "switchovers")
	return withQuery(path, query)
}

// switchoverReader reads a cluster's Switchover records with the person's token.
type switchoverReader func(ctx context.Context, token string) ([]v1alpha2.Switchover, error)

// serveSwitchovers serves the Switchovers list (/switchovers, ?cluster= for one cluster's): the records each cluster's
// API server lets the person list, with the person's own token, and for each cluster it does not, why.
func serveSwitchovers(names []string, consoles map[string]*clusterConsole, display *template.Template) http.HandlerFunc {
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
		l := switchoverList{Selected: selected, Namespace: namespace, Results: make([]switchoverResult, len(visible))}
		// a cluster the console does not have gets no stream (streamHref)
		l.Stream = consoles[names[0]].place.switchoverStream(selected)
		var group sync.WaitGroup
		asked := names[0]
		if len(visible) > 0 {
			asked = visible[0]
		}
		group.Go(func() { l.Viewer = consoles[asked].who(r.Context(), token) })
		for i, name := range visible {
			group.Go(func() {
				ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
				defer cancel()
				result := switchoverResult{Cluster: name}
				found, err := consoles[name].switchovers(ctx, token)
				if err != nil {
					result.Notice = switchoversNotice(err, "list")
				}
				for _, s := range found {
					result.Items = append(result.Items, switchoverView{Switchover: s, Cluster: name, Place: consoles[name].place})
				}
				l.Results[i] = result
			})
		}
		group.Wait()
		servePage(w, r, display, "switchovers", l, http.StatusOK)
	}
}

// switchoverPage is a switchover's page; Missing says why it shows none, with its heading.
type switchoverPage struct {
	Viewer           viewer
	Cluster, Name    string
	Switchover       *switchoverView
	Heading, Missing string
	// Stream is the page's live stream, which follows its cluster's Switchover records.
	Stream string
}

// Title is the page's title: the switchover's kind and its name.
func (p switchoverPage) Title() string { return "Switchover " + p.Name + " · Yoink!" }

// List is the cluster's Switchovers list.
func (p switchoverPage) List() string {
	return place{Fleet: true}.listHref("switchovers", p.Cluster, "", nil, "")
}

// showSwitchover serves a switchover's page, /switchovers/<name> below its cluster, read with the person's own token.
func showSwitchover(page *template.Template, dyn func(string) (dynamic.Interface, error), here place, who func(context.Context, string) viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		name := r.PathValue("name")
		if len(validation.IsDNS1123Subdomain(name)) != 0 {
			writeError(w, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		viewerRead := make(chan viewer, 1)
		go func() { viewerRead <- who(ctx, token) }()
		client, err := dyn(token)
		if err != nil {
			clientFailed(w, r, page, here.Cluster, err)
			return
		}
		found, err := statusview.ReadSwitchover(ctx, client, name)
		v := switchoverPage{Cluster: here.Cluster, Name: name, Stream: here.switchoverStream(here.Cluster)}
		code := http.StatusOK
		switch {
		case apierrors.IsUnauthorized(err):
			writeError(w, http.StatusUnauthorized)
			return
		case errors.Is(err, context.DeadlineExceeded):
			readFailed(w, r, page, here.Cluster, err)
			return
		case isObjectNotFound(err):
			code, v.Heading = http.StatusNotFound, "No such switchover"
			v.Missing = "Cluster " + here.Cluster + " holds no Switchover " + name + ". A run writes its record into its target, its source or both, as its plan says, from its first step on; in a cluster without the kind or the run's API binding, its journal is its only record."
		case apierrors.IsForbidden(err):
			code, v.Heading, v.Missing = http.StatusForbidden, "You may not read this switchover", "Cluster "+here.Cluster+": "+switchoversNotice(err, "get")
		case err != nil:
			code, v.Heading, v.Missing = http.StatusServiceUnavailable, "The switchover cannot be shown now", "Cluster "+here.Cluster+": "+switchoversNotice(err, "get")
		default:
			v.Switchover = &switchoverView{Switchover: found, Cluster: here.Cluster, Place: here}
			for _, dataSet := range slices.Sorted(maps.Keys(found.Spec.Points)) {
				v.Switchover.TakenPoints = append(v.Switchover.TakenPoints, v.Switchover.lookupPoint(ctx, client, dataSet))
			}
		}
		v.Viewer = <-viewerRead
		servePage(w, r, page, "switchover", v, code)
	}
}

// isObjectNotFound tells an object the cluster does not hold from a kind it does not serve, which answers NotFound
// too: the API server names the missing object in the details.
func isObjectNotFound(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	details := status.Status().Details
	return details != nil && details.Name != ""
}
