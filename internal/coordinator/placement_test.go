package coordinator

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	storage "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const zoneKey = "topology.kubernetes.io/zone"

func inZone(zone string) core.NodeSelectorTerm {
	return core.NodeSelectorTerm{MatchExpressions: []core.NodeSelectorRequirement{{Key: zoneKey, Operator: core.NodeSelectorOpIn, Values: []string{zone}}}}
}

// zonalClaim makes the namespace's claim name bound to a volume of zone.
func zonalClaim(t *testing.T, e *env, name, zone string) {
	t.Helper()
	pv := &core.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name},
		Spec: core.PersistentVolumeSpec{NodeAffinity: &core.VolumeNodeAffinity{Required: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{inZone(zone)}}}}}
	if _, err := e.kube.CoreV1().PersistentVolumes().Create(t.Context(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	claim, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		claim, err = e.kube.CoreV1().PersistentVolumeClaims("shop").Create(t.Context(), &core.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name},
			Spec:       core.PersistentVolumeClaimSpec{Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("1Gi")}}},
		}, metav1.CreateOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	claim.Spec.VolumeName = pv.Name
	if _, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Update(t.Context(), claim, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// requiredZones are the zones a Pod template's node affinity requires.
func requiredZones(spec core.PodSpec) []core.NodeSelectorTerm {
	if a := spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	}
	return nil
}

// A capture whose step gets a frozen copy of a claim in another zone than the cluster's default runs its stream server
// in that zone, where the run volume is then provisioned beside it, and its step Pods with it.
func TestACapturesStreamServerRunsInTheZoneOfItsFrozenClaim(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	zonalClaim(t, e, "data-orders-0", "zone-b")
	capture, _, _ := unstructured.NestedSlice(e.reg.catalog.Procedure.Object, "spec", "actions", "capture")
	second := capture[1].(map[string]any)
	second["bind"] = "sourceReader"
	_ = unstructured.SetNestedSlice(e.reg.catalog.Procedure.Object, []any{capture[0], second}, "spec", "actions", "capture")
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	server, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), streamJobName(e.get()), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := requiredZones(server.Spec.Template.Spec); !equality.Semantic.DeepEqual(got, []core.NodeSelectorTerm{inZone("zone-b")}) {
		t.Fatalf("the stream server requires %+v", got)
	}
}

// A run whose volumes no node can attach together fails before it starts anything, with the volumes named: here the
// run volume's StorageClass allows zone-a alone and the claim a step gets a copy of lies in zone-b.
func TestARunWhoseVolumesCannotMeetFailsAtOnce(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	zonalClaim(t, e, "data-orders-0", "zone-b")
	if _, err := e.kube.StorageV1().StorageClasses().Create(t.Context(), &storage.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: "zonal-a"},
		AllowedTopologies: []core.TopologySelectorTerm{{MatchLabelExpressions: []core.TopologySelectorLabelRequirement{{Key: zoneKey, Values: []string{"zone-a"}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	capture, _, _ := unstructured.NestedSlice(e.reg.catalog.Procedure.Object, "spec", "actions", "capture")
	second := capture[1].(map[string]any)
	second["bind"] = "sourceReader"
	_ = unstructured.SetNestedSlice(e.reg.catalog.Procedure.Object, []any{capture[0], second}, "spec", "actions", "capture")
	for range 3 {
		r := e.runner()
		r.StorageClass = "zonal-a"
		b := e.get()
		if err := r.Reconcile(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != string(failure.InvalidDeclaration) || !strings.Contains(s.Message, "data-orders-0") || !strings.Contains(s.Message, "zone-a") || !strings.Contains(s.Message, "zone-b") {
		t.Fatalf("%+v", s)
	}
	if jobs, _ := e.kube.BatchV1().Jobs("shop").List(t.Context(), metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Fatalf("a run whose volumes cannot meet started %d Jobs", len(jobs.Items))
	}
}

// An into whose step gets a frozen copy of the target's claim in another zone fetches in that zone: the fetch serves the
// steps, which run on its node, and the run volume is provisioned beside it.
func TestAnIntosFetchRunsInTheZoneOfItsStepsFrozenClaim(t *testing.T) {
	e, restore, cat := intoEnv(t)
	withSnapshotOf(t, e, "database-owner-writer")
	zonalClaim(t, e, "data-orders-new-0", "zone-b")
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	fetch, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(restore.GetUID()), fetchStep), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := requiredZones(fetch.Spec.Template.Spec); !equality.Semantic.DeepEqual(got, []core.NodeSelectorTerm{inZone("zone-b")}) {
		t.Fatalf("the into's fetch requires %+v", got)
	}
}

// Two zonal requirements meet where both allow a value; zones of one key that differ meet nowhere.
func TestNodeRequirementsIntersect(t *testing.T) {
	ab := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{{MatchExpressions: []core.NodeSelectorRequirement{{Key: zoneKey, Operator: core.NodeSelectorOpIn, Values: []string{"zone-a", "zone-b"}}}}}}
	b := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{inZone("zone-b")}}
	c := &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{inZone("zone-c")}}
	if got := intersectNodes(ab, b); len(got.NodeSelectorTerms) != 1 {
		t.Fatalf("a or b with b: %+v", got)
	}
	if got := intersectNodes(b, c); len(got.NodeSelectorTerms) != 0 {
		t.Fatalf("b with c: %+v", got)
	}
	if got := intersectNodes(nil, c); !equality.Semantic.DeepEqual(got, c) {
		t.Fatalf("anywhere with c: %+v", got)
	}
}

// A recover whose step gets a frozen copy of the subject's claim in another zone fetches in that zone: its
// steps run on the fetch's node, where the copy can then be attached.
func TestARecoversFetchRunsInTheZoneOfItsStepsFrozenClaim(t *testing.T) {
	e, restore, cat := recoverEnv(t, 0, nil)
	withSnapshotOf(t, e, "database-owner-writer")
	zonalClaim(t, e, "data-orders-0", "zone-b")
	run := intoRun{t: t, e: e, restore: restore, cat: cat}
	run.reconcile()
	run.finalBackup(api.RunSucceeded)
	run.reconcile()
	fetch, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(restore.GetUID()), fetchStep), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := requiredZones(fetch.Spec.Template.Spec); !equality.Semantic.DeepEqual(got, []core.NodeSelectorTerm{inZone("zone-b")}) {
		t.Fatalf("the recover's fetch requires %+v", got)
	}
}

// withSnapshotOf adds to a grant a frozen copy of its subject's claim data-<name>-0.
func withSnapshotOf(t *testing.T, e *env, name string) {
	t.Helper()
	grant, err := e.platform.Resource(Grants).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	subjects, _, _ := unstructured.NestedSlice(grant.Object, "spec", "subjects")
	subjects[0].(map[string]any)["volumeSnapshot"] = map[string]any{"claim": map[string]any{"nameFrom": "metadata.name", "prefix": "data-", "suffix": "-0"}, "snapshotClassName": "snapshots"}
	_ = unstructured.SetNestedSlice(grant.Object, subjects, "spec", "subjects")
	if _, err := e.platform.Resource(Grants).Update(t.Context(), grant, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}
