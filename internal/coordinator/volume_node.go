package coordinator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// createOrGetJob returns a run's Job of this name, creating it from want when it does not exist yet. A new Job that
// mounts the run's volume prefers the node of the run's newest Pod that mounted it (runVolumeNode): the volume is
// attached there, so the next Pod of the run starts without detaching and attaching it again.
func (r *Runner) createOrGetJob(ctx context.Context, want *batch.Job, ownerUID any) (*batch.Job, error) {
	jobs := r.Kube.BatchV1().Jobs(want.Namespace)
	job, err := jobs.Get(ctx, want.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if claim := runClaim(want.Spec.Template.Spec); claim != "" {
			node, nodeErr := r.runVolumeNode(ctx, want.Namespace, want.Labels[api.Key("run")], claim)
			if nodeErr != nil {
				return nil, nodeErr
			}
			preferNode(&want.Spec.Template.Spec, node)
		}
		want.Spec.Template.Spec.PriorityClassName = r.WorkloadPriorityClassName
		job, err = jobs.Create(ctx, want, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			job, err = jobs.Get(ctx, want.Name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, err
	}
	if len(job.OwnerReferences) != 1 || fmt.Sprint(job.OwnerReferences[0].UID) != fmt.Sprint(ownerUID) {
		return nil, errors.New("job belongs to another run")
	}
	return job, nil
}

// runClaim is the claim a Pod mounts as its run volume (the volume named run), if any.
func runClaim(p core.PodSpec) string {
	for _, v := range p.Volumes {
		if v.Name == "run" && v.PersistentVolumeClaim != nil {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return ""
}

// runVolumeNode is the node of the run's newest Pod that mounted its run volume (claim), or none.
func (r *Runner) runVolumeNode(ctx context.Context, namespace, run, claim string) (string, error) {
	if run == "" {
		return "", nil
	}
	pods, err := r.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: api.Key("run") + "=" + run})
	if err != nil {
		return "", err
	}
	var newest *core.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName == "" || runClaim(p.Spec) != claim {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&p.CreationTimestamp) {
			newest = p
		}
	}
	if newest == nil {
		return "", nil
	}
	return newest.Spec.NodeName, nil
}

// preferNode adds to a Pod's affinity a preference for the node of this name, a preference only: a Pod that cannot run
// there runs elsewhere. What the Pod requires already, a zone for one, stays: a preference never loosens a requirement.
func preferNode(spec *core.PodSpec, node string) {
	if node == "" {
		return
	}
	if spec.Affinity == nil {
		spec.Affinity = &core.Affinity{}
	}
	if spec.Affinity.NodeAffinity == nil {
		spec.Affinity.NodeAffinity = &core.NodeAffinity{}
	}
	a := spec.Affinity.NodeAffinity
	a.PreferredDuringSchedulingIgnoredDuringExecution = append(a.PreferredDuringSchedulingIgnoredDuringExecution, core.PreferredSchedulingTerm{
		Weight: 100, Preference: core.NodeSelectorTerm{MatchFields: []core.NodeSelectorRequirement{{Key: "metadata.name", Operator: core.NodeSelectorOpIn, Values: []string{node}}}},
	})
}

// frozenClaimNodes are the nodes that can attach the claim a capture step of the run gets a frozen copy of (a grant's
// volumeSnapshot), as its bound volume's node affinity says, or none. A volume restored from a snapshot stays where its
// source is, and the run volume is provisioned where the run's first Pod lands, so every Pod of such a run requires
// these nodes from the first step on. The first bound action's claim decides; an unbound claim requires nothing.
func (r *Runner) frozenClaimNodes(ctx context.Context, c enrollment.CaptureCatalog, proc procedureSpec) (*core.NodeSelector, error) {
	for _, raw := range proc.Actions.Capture {
		var action struct {
			Bind string `json:"bind"`
		}
		if err := json.Unmarshal(raw, &action); err != nil {
			return nil, declaration(err)
		}
		b, ok := proc.CaptureBindings[action.Bind]
		if action.Bind == "" || !ok || b.GrantRef == "" || b.ConfigRef == "" {
			continue
		}
		g, _, err := r.bindingResources(ctx, b.GrantRef, b.ConfigRef)
		if err != nil {
			return nil, declaration(err)
		}
		source, err := r.bindingSource(ctx, c, b.From)
		if err != nil {
			return nil, declaration(err)
		}
		granted, err := g.Resolve(c.DataSet.GetNamespace(), source)
		if err != nil {
			return nil, declaration(err)
		}
		if granted.Claim == "" {
			continue
		}
		claim, err := r.Kube.CoreV1().PersistentVolumeClaims(c.DataSet.GetNamespace()).Get(ctx, granted.Claim, metav1.GetOptions{})
		if err != nil || claim.Spec.VolumeName == "" {
			return nil, err
		}
		pv, err := r.Kube.CoreV1().PersistentVolumes().Get(ctx, claim.Spec.VolumeName, metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		if a := pv.Spec.NodeAffinity; a != nil && a.Required != nil {
			return a.Required.DeepCopy(), nil
		}
		return nil, nil
	}
	return nil, nil
}
