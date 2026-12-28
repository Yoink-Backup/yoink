package coordinator

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// A run's step Pods run on the node of its stream server (streams.go), and the scheduler places the server first: a
// step Pod that then finds no room on the server's node waits there without end, since its required Pod affinity keeps
// it off every other node and keeps the cluster autoscaler from adding one for it. The coordinator bounds the pair's
// placement instead. A step Pod that stayed unschedulable for the placement deadline moves the server: the coordinator
// records the server's node in the run's status (avoidedNodes), removes the server's Job and starts it again on any
// node but those, a new one the autoscaler adds among them, and the waiting step Pod follows it there. A server that
// served a step of the run already holds its records and never moves, a server moves at most MaxServerMoves times, and a
// server that finds no node itself waits no longer than the deadline either: each of those fails the run as
// Unschedulable with the scheduler's words.

// DefaultPlacementDeadline is how long a run's server and the Pods beside it may stay unschedulable when the Runner
// names no deadline.
const DefaultPlacementDeadline = 15 * time.Minute

// MaxServerMoves is how often a run's stream server moves off a node that had no room for a step beside it.
const MaxServerMoves = 3

// placementDeadline is how long a run's Pod may stay unschedulable.
func (r *Runner) placementDeadline() time.Duration {
	return cmp.Or(r.PlacementDeadline, DefaultPlacementDeadline)
}

// serverPlacement looks at the run's stream server, the Job server whose Pods carry the step label step, and at the
// run's Pods that must run beside it. It answers the node to move the server off when a Pod beside it found no room
// there within the placement deadline and the server may move (moved are the nodes it left already), and a failure
// of the class Unschedulable when the server itself found no node within the deadline or a Pod beside it found no
// room and the server may not move.
func (r *Runner) serverPlacement(ctx context.Context, run *unstructured.Unstructured, server, step string, moved []string) (string, error) {
	job, err := r.Kube.BatchV1().Jobs(run.GetNamespace()).Get(ctx, server, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil || job.DeletionTimestamp != nil {
		return "", err
	}
	pods, err := r.Kube.CoreV1().Pods(run.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: api.Key("run") + "=" + string(run.GetUID())})
	if err != nil {
		return "", err
	}
	deadline, now := r.placementDeadline(), r.Now()
	var serving *core.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Labels["batch.kubernetes.io/controller-uid"] == string(job.UID) && waitingOrRunning(p) &&
			(serving == nil || serving.CreationTimestamp.Before(&p.CreationTimestamp)) {
			serving = p
		}
	}
	if serving == nil {
		return "", nil
	}
	if serving.Spec.NodeName == "" {
		if why, waits := unschedulable(serving); waits && now.Sub(serving.CreationTimestamp.Time) > deadline {
			return "", failure.Classed(failure.Unschedulable, fmt.Errorf("the run's %s server found no node within %s: %s", step, deadline, why))
		}
		return "", nil
	}
	node, since := serving.Spec.NodeName, scheduledAt(serving)
	served := false
	var stuck *core.Pod
	var why string
	for i := range pods.Items {
		p := &pods.Items[i]
		if !besideStep(p.Spec, step) {
			continue
		}
		if p.Spec.NodeName == node {
			served = true
			continue
		}
		reason, waits := unschedulable(p)
		if p.Spec.NodeName != "" || !waitingOrRunning(p) || !waits {
			continue
		}
		if now.Sub(later(p.CreationTimestamp.Time, since)) > deadline && stuck == nil {
			stuck, why = p, reason
		}
	}
	switch {
	case stuck == nil:
		return "", nil
	case !served && len(moved) < MaxServerMoves:
		return node, nil
	}
	because := "it served a step already"
	if !served {
		because = fmt.Sprintf("it moved %d times already, off %v", len(moved), moved)
	}
	return "", failure.Classed(failure.Unschedulable, fmt.Errorf("the Pod %s found no room beside the run's %s server on node %s within %s, and the server stays since %s: %s",
		stuck.Name, step, node, deadline, because, why))
}

// movedMessage is what a run says while its server moves off node, the moves'th time.
func movedMessage(step, node string, moves int) string {
	return fmt.Sprintf("the run's %s server moves off node %s (move %d of at most %d): a step found no room beside it there within the placement deadline",
		step, node, moves, MaxServerMoves)
}

// moveServer removes the run's server's Job and its Pod, so that a later pass starts it again off the nodes the run
// avoids. The Job goes only once its Pod is gone, so the run's steps never see two servers.
func (r *Runner) moveServer(ctx context.Context, namespace, name string) error {
	foreground := metav1.DeletePropagationForeground
	return ignoreGone(r.Kube.BatchV1().Jobs(namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &foreground}))
}

// waitingOrRunning tells whether a Pod has not ended and is not being removed.
func waitingOrRunning(p *core.Pod) bool {
	return p.DeletionTimestamp == nil && p.Status.Phase != core.PodSucceeded && p.Status.Phase != core.PodFailed
}

// unschedulable is the scheduler's message for a Pod it found no node for, and whether it did.
func unschedulable(p *core.Pod) (string, bool) {
	for _, c := range p.Status.Conditions {
		if c.Type == core.PodScheduled && c.Status == core.ConditionFalse && c.Reason == core.PodReasonUnschedulable {
			return c.Message, true
		}
	}
	return "", false
}

// scheduledAt is when the scheduler placed a Pod.
func scheduledAt(p *core.Pod) time.Time {
	for _, c := range p.Status.Conditions {
		if c.Type == core.PodScheduled && c.Status == core.ConditionTrue && !c.LastTransitionTime.IsZero() {
			return c.LastTransitionTime.Time
		}
	}
	if p.Status.StartTime != nil {
		return p.Status.StartTime.Time
	}
	return p.CreationTimestamp.Time
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// besideStep tells whether a Pod must run on the node of the run's server whose Pods carry the step label step.
func besideStep(spec core.PodSpec, step string) bool {
	if spec.Affinity == nil || spec.Affinity.PodAffinity == nil {
		return false
	}
	return slices.ContainsFunc(spec.Affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution, func(t core.PodAffinityTerm) bool {
		return t.TopologyKey == core.LabelHostname && t.LabelSelector != nil && t.LabelSelector.MatchLabels[api.Key("step")] == step
	})
}

// avoidNodes adds to a required node selector that a Pod runs on none of these nodes, within every term; nodes nil
// requires nothing else. Each node is a requirement of its own: the API server accepts exactly one value in a
// matchFields requirement. It returns a copy and never changes the selector it was given.
func avoidNodes(nodes *core.NodeSelector, avoid []string) *core.NodeSelector {
	if len(avoid) == 0 {
		return nodes
	}
	out := nodes.DeepCopy()
	if out == nil || len(out.NodeSelectorTerms) == 0 {
		out = &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{}}}
	}
	for i := range out.NodeSelectorTerms {
		for _, node := range avoid {
			out.NodeSelectorTerms[i].MatchFields = append(out.NodeSelectorTerms[i].MatchFields,
				core.NodeSelectorRequirement{Key: "metadata.name", Operator: core.NodeSelectorOpNotIn, Values: []string{node}})
		}
	}
	return out
}
