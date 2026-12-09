package coordinator

import (
	"context"
	"errors"
	"fmt"

	"github.com/Yoink-Backup/yoink/internal/api"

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
