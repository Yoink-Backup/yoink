package coordinator

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kt "k8s.io/client-go/testing"
)

// fullQuota makes the fake API server answer as one whose ResourceQuota is used up: the quota admission runs before
// the name's conflict, so a create of any object that already exists is refused as Forbidden, not AlreadyExists, as
// steel's web-app refused the running target's Pod on the restore test's next pass (2026-11-28, "exceeded quota:
// product").
func fullQuota(e *env) {
	e.kube.PrependReactor("create", "*", func(action kt.Action) (bool, kruntime.Object, error) {
		create, ok := action.(kt.CreateAction)
		if !ok {
			return false, nil, nil
		}
		obj, err := meta.Accessor(create.GetObject())
		if err != nil || obj.GetName() == "" {
			return false, nil, nil
		}
		resource := action.GetResource()
		if _, err := e.kube.Tracker().Get(resource, action.GetNamespace(), obj.GetName()); err == nil {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: resource.Group, Resource: resource.Resource}, obj.GetName(),
				fmt.Errorf("exceeded quota: product, requested: limits.cpu=1, used: limits.cpu=4500m, limited: limits.cpu=5"))
		}
		return false, nil, nil
	})
}

// A restore test whose namespace's quota is full runs to its end: every pass reads what the run already holds before it
// creates anything, so the objects that exist never meet the quota a second time.
func TestADrillInAFullQuotaReadsWhatItHoldsBeforeItCreates(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	fullQuota(e)
	ns, uid := "shop", string(restore.GetUID())
	reconcile := func() {
		t.Helper()
		b, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := e.runner()
		r.Catalogs = cat
		if err := r.ReconcileRestore(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(job, container string, result any) {
		t.Helper()
		j, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), job, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"result": result})
		if _, err := e.kube.CoreV1().Pods(ns).Create(t.Context(), &core.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: job + "-pod", Labels: podLabels(j)},
			Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: stepContainer(j, container), State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: string(raw)}}}}},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
		if _, err := e.kube.BatchV1().Jobs(ns).UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	reconcile() // the fetch Job exists
	complete(shortName(uid, "fetch"), "fetch", map[string]any{"point": point, "run": "20261127t120000z", "files": 1})
	reconcile()
	reconcile() // the target's Pod, volume, Service and credentials exist, and it is not ready yet
	target := shortName(uid, "target-postgres")
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), target, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	reconcile() // the restore step's plan and Job exist
	restoreJob := shortName(uid, "r1")
	complete(restoreJob, "step", map[string]any{"stepDigest": planDigestOf(t, e, ns, restoreJob)})
	reconcile()
	verifyJob := shortName(uid, "v1")
	reconcile()
	complete(verifyJob, "step", map[string]any{"stepDigest": planDigestOf(t, e, ns, verifyJob)})
	reconcile()
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	if c := meta.FindStatusCondition(s.Conditions, Succeeded); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("a restore test in a full quota did not succeed: %+v", s)
	}
}

// refuseTargetPods makes the fake API server refuse every new target Pod as a full ResourceQuota does.
func refuseTargetPods(e *env) {
	e.kube.PrependReactor("create", "pods", func(action kt.Action) (bool, kruntime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "target",
			fmt.Errorf("exceeded quota: product, requested: limits.cpu=1, used: limits.cpu=4500m, limited: limits.cpu=5"))
	})
}
