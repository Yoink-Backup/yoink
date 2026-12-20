package coordinator

import (
	"cmp"
	"errors"

	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// catalogContentDigest is the content digest (contentdigest) of a frozen catalog's procedure with the runtimes it
// froze and the platform image the run's steps run with: what the steps of a capture, or of a restore of its point, run
// with. The catalog froze the live declarations' specs as they were, so for a catalog frozen now it is the digest
// LiveContentDigest computes from the cluster.
func catalogContentDigest(c enrollment.CaptureCatalog, image string) (string, error) {
	if c.Procedure == nil {
		return "", errors.New("the catalog names no procedure")
	}
	spec, _, _ := unstructured.NestedMap(c.Procedure.Object, "spec")
	var runtimes []contentdigest.Object
	for _, rt := range c.Runtimes {
		if rt == nil {
			continue
		}
		rtSpec, _, _ := unstructured.NestedMap(rt.Object, "spec")
		runtimes = append(runtimes, contentdigest.Object{Kind: rt.GetKind(), Namespace: rt.GetNamespace(), Name: rt.GetName(), Spec: rtSpec})
	}
	p := contentdigest.Object{Kind: c.Procedure.GetKind(), Namespace: c.Procedure.GetNamespace(), Name: c.Procedure.GetName(), Spec: spec}
	return contentdigest.Of(p, runtimes, image)
}

// platformImageOf is the platform image whose program a run's Jobs and Pods run, the run a Backup or a Restore: a change
// test's step image, else the image recorded by the first leader, else the current coordinator's own.
func (r *Runner) platformImageOf(run *unstructured.Unstructured) string {
	image, _, _ := unstructured.NestedString(run.Object, "spec", "changeTest", "stepImage")
	recorded, _, _ := unstructured.NestedString(run.Object, "status", "stepImage")
	return cmp.Or(image, recorded, r.PlatformImage)
}

// recordStepImage records once, before a restore of a sealed point starts its first step, what its steps run with: the
// platform image (platformImageOf) and the content digest of the point's procedure, as its catalog froze it or as it
// replaces that, and its runtimes with that image. The next write of the restore's status stores it.
func (r *Runner) recordStepImage(restore *unstructured.Unstructured, c enrollment.CaptureCatalog, status *restoreStatus) {
	if status.StepImage != "" {
		return
	}
	status.StepImage = r.platformImageOf(restore)
	var err error
	if status.ProcedureDigest, err = catalogContentDigest(c, status.StepImage); err != nil {
		r.Log.Warn("no content digest of the restore's procedure", "namespace", restore.GetNamespace(), "restore", restore.GetName(), "error", err)
	}
}
