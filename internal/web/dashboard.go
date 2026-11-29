package web

import (
	"sort"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// operation is one card of the live activity: a running backup or restore test, or a restore in progress. Href opens its
// record in its view; Cluster names its cluster on the fleet's overview.
type operation struct {
	Kind, Namespace, Name, Phase, Step, Href, Cluster string
	Started                                           *metav1.Time
	CompletedSteps, ReportedSteps                     int
}

type recordLink struct{ UID, Name string }

// dashboard is a cluster's list: View is its section (overview, datasets or restores) and Place where the cluster's pages
// are.
type dashboard struct {
	View   string
	Place  place
	Viewer viewer
	Status
	JobControls   map[string]browserControls
	Activity      []operation
	CurrentSource map[string]string
	LatestRequest map[string]recordLink
}

// statusTone is the state a phase shows in its pill: ok, run, warn, fail, or off for what waits or is unknown.
func statusTone(phase string) string {
	switch phase {
	case api.Succeeded, api.RestoreVerified, "Ready", "Registered":
		return "ok"
	case api.Failed, api.RestoreAborted, "Incorrect":
		return "fail"
	case api.Running, api.RunCaptured, api.RestoreRestoring:
		return "run"
	default:
		return "off"
	}
}

// inProgress is a restore phase that is not over: running or pending.
func inProgress(phase string) bool {
	return statusTone(phase) == "run" || phase == api.RestorePending
}

// restorePhase is the phase a restore shows: pending before it reports one.
func restorePhase(r statusview.Restore) string {
	if r.Phase == "" {
		return api.RestorePending
	}
	return r.Phase
}

// newDashboard is a cluster's view of a status, with its records' links in its place.
func newDashboard(s Status, controls map[string]browserControls, here place) dashboard {
	d := dashboard{Status: s, Place: here, JobControls: controls, CurrentSource: map[string]string{}, LatestRequest: map[string]recordLink{}}
	sets := make(map[string]statusview.DataSet, len(s.DataSets))
	for _, set := range s.DataSets {
		sets[set.Namespace+"/"+set.Name] = set
	}
	// the data sets' Backups that run
	for _, b := range s.Backups {
		if b.Outcome != statusview.OutcomeRunning {
			continue
		}
		op := operation{Kind: "Backup", Namespace: b.Namespace, Name: b.DataSet, Phase: b.Phase, Href: here.runHref(s.Cluster, b.Namespace, b.Name)}
		started := b.When()
		op.Started = &started
		if step := b.Running(); step != nil {
			op.Step = stepName(*step)
		}
		d.Activity = append(d.Activity, op)
	}
	// Status sorts retained requests newest first. Link only a source in the caller's inventory.
	for _, r := range s.Restores {
		source := r.Namespace + "/" + r.DataSet
		if set, ok := sets[source]; ok {
			if r.SourceUID != "" && r.SourceUID == set.UID && r.UID != "" {
				d.CurrentSource[r.Namespace+"/"+r.Name] = set.UID
				if _, exists := d.LatestRequest[source]; !exists {
					d.LatestRequest[source] = recordLink{r.UID, r.Name}
				}
			}
		}
		phase := restorePhase(r)
		if !inProgress(phase) {
			continue
		}
		op := operation{Kind: "Restore", Name: r.Name, Namespace: r.Namespace, Phase: phase, Started: &r.Created,
			Href: here.runHref(s.Cluster, r.Namespace, r.Name)}
		op.ReportedSteps = len(r.Steps)
		for _, step := range r.Steps {
			if step.State == api.Succeeded {
				op.CompletedSteps++
			}
			if step.State == api.Running && op.Step == "" {
				op.Step = step.Name
			}
		}
		d.Activity = append(d.Activity, op)
	}
	sort.SliceStable(d.Activity, func(i, j int) bool {
		a, b := d.Activity[i].Started, d.Activity[j].Started
		return a != nil && (b == nil || a.Time.After(b.Time))
	})
	return d
}

// Stream is the live stream of the cluster's list.
func (d dashboard) Stream() string { return d.Place.streamHref(d.Cluster, d.Namespace, &d.Status) }
