package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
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

// switchoverView is a Switchover record as the console shows it, in the cluster it was read from: the target of its run.
type switchoverView struct {
	v1alpha2.Switchover
	Cluster string
	Place   place
}

// Href is the switchover's page.
func (s switchoverView) Href() string { return switchoverHref(s.Cluster, s.Name) }

// Started is when the run started, or when its record was written where it records no start.
func (s switchoverView) Started() *metav1.Time {
	t := statusview.SwitchoverStarted(s.Switchover)
	if t.IsZero() {
		return nil
	}
	return &t
}

// Took is how long the run took, from its start to its end; "" while either is not recorded.
func (s switchoverView) Took() string {
	if s.Spec.Started == nil || s.Spec.Ended == nil {
		return ""
	}
	return duration(s.Spec.Ended.Sub(s.Spec.Started.Time))
}

// Tone is the outcome's badge: a run that succeeded or retired its source is ok, one rolled back a warning, as is a
// step undone.
func (s switchoverView) Tone() string { return switchoverTone(s.Spec.Outcome) }

// Word is the outcome in words.
func (s switchoverView) Word() string { return switchoverWord(s.Spec.Outcome) }

func switchoverTone(state string) string {
	switch state {
	case api.Succeeded, "Retired":
		return "ok"
	case api.Failed:
		return "fail"
	case api.Running:
		return "run"
	case "RolledBack":
		return "warn"
	}
	// a step the rollback undid is no problem of its own: the run's outcome carries the warning
	return "off"
}

func switchoverWord(state string) string {
	switch state {
	case "":
		return "Not recorded"
	case "RolledBack":
		return "Rolled back"
	}
	return state
}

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
func (s switchoverStep) Tone() string { return switchoverTone(s.State) }

// Word is the step's state in words.
func (s switchoverStep) Word() string { return switchoverWord(s.State) }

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
func (p switchoverPhase) Tone() string { return switchoverTone(p.State) }

// Word is the phase's state in words.
func (p switchoverPhase) Word() string { return switchoverWord(p.State) }

// Phases are the run's phases as they ran, each step with its phase.
func (s switchoverView) Phases() []switchoverPhase {
	phases := make([]switchoverPhase, 0, len(s.Spec.Phases))
	for _, p := range s.Spec.Phases {
		phase := switchoverPhase{Name: p.Name, State: p.State}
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

// PointNames are the data sets the run took points of, in order.
func (s switchoverView) PointNames() []string {
	names := make([]string, 0, len(s.Spec.Points))
	for name := range s.Spec.Points {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Point is the point the run took of a data set.
func (s switchoverView) Point(dataSet string) string { return s.Spec.Points[dataSet] }

// Terminal is the kubectl command that shows the record.
func (s switchoverView) Terminal() string {
	return s.Place.kubectlStart() + " get switchover " + s.Name + " -o yaml"
}

// switchoversNotice says why a cluster's Switchovers cannot be shown: the person's right, a cluster that does not serve
// the kind, or one that does not answer.
func switchoversNotice(err error, cluster, verb string) string {
	switch {
	case apierrors.IsForbidden(err):
		return "Switchovers need the right to " + verb + " switchovers (" + api.Group + ") in cluster " + cluster +
			", which you do not have there; ask its platform admins for it."
	case apierrors.IsUnauthorized(err):
		return "Cluster " + cluster + " did not accept your sign-in."
	case apierrors.IsNotFound(err):
		return "Cluster " + cluster + " does not serve the Switchover kind: its Yoink! is older than the switchover records."
	}
	return "Cluster " + cluster + " does not answer, so its switchovers cannot be shown now."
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
}

// Switchovers are the listed records of every cluster in scope, newest first.
func (l switchoverList) Switchovers() []switchoverView {
	var all []switchoverView
	for _, r := range l.Results {
		all = append(all, r.Items...)
	}
	slices.SortStableFunc(all, func(a, b switchoverView) int {
		return statusview.SwitchoverStarted(b.Switchover).Compare(statusview.SwitchoverStarted(a.Switchover).Time)
	})
	return all
}

// Count says how many switchovers the list shows.
func (l switchoverList) Count() string {
	n := 0
	for _, r := range l.Results {
		n += len(r.Items)
	}
	if n == 1 {
		return "1 switchover"
	}
	return fmt.Sprintf("%d switchovers", n)
}

// Refused says whether a cluster's switchovers could not be read.
func (l switchoverList) Refused() bool {
	return slices.ContainsFunc(l.Results, func(r switchoverResult) bool { return r.Notice != "" })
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
					result.Notice = switchoversNotice(err, name, "list")
				}
				for _, s := range found {
					result.Items = append(result.Items, switchoverView{s, name, consoles[name].place})
				}
				l.Results[i] = result
			})
		}
		group.Wait()
		var out bytes.Buffer
		if err := display.ExecuteTemplate(&out, "switchovers", l); err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = out.WriteTo(w)
	}
}

// switchoverPage is a switchover's page; Missing says why it shows none, with its heading.
type switchoverPage struct {
	Viewer           viewer
	Cluster, Name    string
	Switchover       *switchoverView
	Heading, Missing string
}

// Title is the page's title: the run's ID, then the section's.
func (p switchoverPage) Title() string { return p.Name + " · Switchovers · Yoink!" }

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
			writeError(w, http.StatusInternalServerError)
			return
		}
		found, err := statusview.ReadSwitchover(ctx, client, name)
		v := switchoverPage{Cluster: here.Cluster, Name: name}
		code := http.StatusOK
		switch {
		case apierrors.IsUnauthorized(err):
			writeError(w, http.StatusUnauthorized)
			return
		case errors.Is(err, context.DeadlineExceeded):
			writeError(w, http.StatusGatewayTimeout)
			return
		case isObjectNotFound(err):
			code, v.Heading = http.StatusNotFound, "No such switchover"
			v.Missing = "Cluster " + here.Cluster + " holds no Switchover " + name + ". A run writes its record into its target when it ends; until then, and in a target without the kind, its journal is its only record."
		case apierrors.IsForbidden(err):
			code, v.Heading, v.Missing = http.StatusForbidden, "You may not read this switchover", switchoversNotice(err, here.Cluster, "get")
		case err != nil:
			code, v.Heading, v.Missing = http.StatusServiceUnavailable, "The switchover cannot be shown now", switchoversNotice(err, here.Cluster, "get")
		default:
			v.Switchover = &switchoverView{found, here.Cluster, here}
		}
		v.Viewer = <-viewerRead
		var out bytes.Buffer
		if err := page.ExecuteTemplate(&out, "switchover", v); err != nil {
			writeError(w, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(code)
		_, _ = out.WriteTo(w)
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
