package coordinator

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var upstreamDigest = "sha256:" + strings.Repeat("b", 64)

// liveProcedure is the cluster's procedure postgres now, a later generation of the point's frozen one: its restore runs
// another command in another runtime, which only the cluster declares, and it names the frozen generations it replaces.
func liveProcedure(t *testing.T, frozen *unstructured.Unstructured, artifacts map[string]any, replaces ...map[string]any) *unstructured.Unstructured {
	t.Helper()
	live := frozen.DeepCopy()
	live.SetGeneration(frozen.GetGeneration() + 4)
	if len(replaces) == 1 && replaces[0]["allEarlier"] == true {
		// created again after the point's run (20261127t120000z)
		live.SetUID("uid-recreated")
		live.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)))
	}
	spec := live.Object["spec"].(map[string]any)
	spec["artifacts"] = artifacts
	spec["actions"].(map[string]any)["restore"] = []any{map[string]any{
		"runtimeRef": map[string]any{"kind": "ClusterBackupRuntime", "name": "upstream"},
		"stdin":      map[string]any{"artifact": "dump"}, "exec": []any{"pg_restore", "--from-the-replacement"},
	}}
	var listed []any
	for _, r := range replaces {
		listed = append(listed, r)
	}
	if listed != nil {
		spec["replaces"] = listed
	}
	return live
}

func upstreamRuntime() *unstructured.Unstructured {
	return object(g, "ClusterBackupRuntime", "", "upstream", map[string]any{"image": map[string]any{
		"digest": upstreamDigest, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/upstream"}},
	}})
}

// restoreWithLive runs a restore test of the point, with the live objects in the cluster, until its restore step is
// released or the Restore ends; it returns that step's image (empty when none was released), its plan and the Restore's
// status.
func restoreWithLive(t *testing.T, live func(frozen *unstructured.Unstructured) []*unstructured.Unstructured) (string, string, restoreStatus) {
	t.Helper()
	r := releaseWithLive(t, live)
	return r.image, r.plan, r.status()
}

// released is a restore test whose restore step was released, or that ended before: the step's image and plan (empty
// when none was released), and the means to change the cluster and reconcile it again.
type released struct {
	e         *env
	image     string
	plan      string
	status    func() restoreStatus
	reconcile func()
	stepPlan  func() string
}

// releaseWithLive runs a restore test of the point, with the live objects in the cluster, until its restore step is
// released or the Restore ends.
func releaseWithLive(t *testing.T, live func(frozen *unstructured.Unstructured) []*unstructured.Unstructured) released {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	frozen, err := pointCatalog(cat.raw, restoreIdentity(t, e, restore))
	if err != nil {
		t.Fatal(err)
	}
	gvrOf := func(o *unstructured.Unstructured) schema.GroupVersionResource {
		return api.DataSets.GroupVersion().WithResource(strings.ToLower(o.GetKind()) + "s")
	}
	for _, o := range live(frozen.Procedure) {
		if _, err := e.platform.Resource(gvrOf(o)).Namespace(o.GetNamespace()).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	ns, uid := "shop", string(restore.GetUID())
	status := func() restoreStatus {
		b, err := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var s restoreStatus
		_ = api.Decode(b.Object, &s, "status")
		return s
	}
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
	stepPlan := func() string {
		plan, err := e.kube.CoreV1().ConfigMaps(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return plan.Data[PlanKey("restore-1")]
	}
	out := released{e: e, status: status, reconcile: reconcile, stepPlan: stepPlan}
	reconcile()
	if s := status(); s.Phase == api.Failed {
		return out
	}
	finishJob(t, e, ns, shortName(uid, "fetch"), "fetch", map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}}, false)
	reconcile()
	if s := status(); s.Phase == api.Failed {
		return out
	}
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err, status())
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		return out
	}
	out.plan = stepPlan()
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "restore-1" {
			out.image = c.Image
			return out
		}
	}
	t.Fatal("the step Job has no step container")
	return out
}

func restoreIdentity(t *testing.T, _ *env, restore *unstructured.Unstructured) enrollment.Identity {
	t.Helper()
	var spec restoreSpec
	if err := api.Decode(restore.Object, &spec, "spec"); err != nil {
		t.Fatal(err)
	}
	return spec.identity(restore.GetNamespace())
}

func step(s restoreStatus, name string) api.Step {
	for _, x := range s.Steps {
		if x.Name == name {
			return x
		}
	}
	return api.Step{}
}

var dumpOnly = map[string]any{"dump": map[string]any{"path": "/point/database.dump"}}

// A point restores with the procedure its catalog froze while the cluster's procedure of the same name names no
// earlier generation it replaces, whatever that procedure declares now.
func TestAPointRunsItsFrozenProcedure(t *testing.T) {
	image, plan, s := restoreWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{liveProcedure(t, frozen, dumpOnly), upstreamRuntime()}
	})
	if image != "registry.example/pg@"+frozenClient || strings.Contains(plan, "--from-the-replacement") || s.Procedure != nil || step(s, "restore-1").Procedure != nil {
		t.Fatalf("%s %+v", image, s)
	}
}

// A procedure that declares a point's frozen generation replaced (spec.replaces: by its uid and generation, by its uid
// alone for every earlier generation, or by the digest of its frozen spec) restores the point with its own actions, in
// its own runtimes, which the point never froze; the Restore and each step record which generation ran instead of which
// and why.
func TestADeclaredProcedureReplacementRestoresThePoint(t *testing.T) {
	for name, replaces := range map[string]func(frozen *unstructured.Unstructured) map[string]any{
		"uid and generation": func(f *unstructured.Unstructured) map[string]any {
			return map[string]any{"uid": string(f.GetUID()), "generation": f.GetGeneration(), "reason": "one upstream image per step"}
		},
		"every earlier generation": func(f *unstructured.Unstructured) map[string]any {
			return map[string]any{"uid": string(f.GetUID()), "reason": "one upstream image per step"}
		},
		// a procedure object deleted and created again, as a reinstall of its CRDs does: another uid
		"every earlier generation of the name": func(*unstructured.Unstructured) map[string]any {
			return map[string]any{"allEarlier": true, "reason": "one upstream image per step"}
		},
		"spec digest": func(f *unstructured.Unstructured) map[string]any {
			d, err := procedure.SpecDigest(f)
			if err != nil {
				t.Fatal(err)
			}
			return map[string]any{"digest": d, "reason": "one upstream image per step"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			var frozenProc *unstructured.Unstructured
			image, plan, s := restoreWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
				frozenProc = frozen
				return []*unstructured.Unstructured{liveProcedure(t, frozen, dumpOnly, replaces(frozen)), upstreamRuntime()}
			})
			if image != "registry.example/upstream@"+upstreamDigest || !strings.Contains(plan, "--from-the-replacement") {
				t.Fatalf("the replacement's action runs in its runtime: %s %s %+v", image, plan, s)
			}
			want, err := procedure.SpecDigest(frozenProc)
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []*api.StepProcedure{s.Procedure, step(s, "restore-1").Procedure} {
				if got == nil || got.Generation != frozenProc.GetGeneration()+4 || got.Reason != "one upstream image per step" || got.Replaces == nil ||
					got.Replaces.UID != string(frozenProc.GetUID()) || got.Replaces.Generation != frozenProc.GetGeneration() || got.Replaces.Digest != want {
					t.Fatalf("recorded %+v", got)
				}
			}
		})
	}
}

// A replacement restores only what the point holds: a procedure whose artifacts are not all the frozen procedure's, of
// the same type and path, fails the Restore and says which artifact the point lacks, before any step runs.
func TestAReplacementWithArtifactsThePointLacksFailsTheRestore(t *testing.T) {
	for name, artifacts := range map[string]map[string]any{
		"another artifact": {"dump": dumpOnly["dump"], "metadata": map[string]any{"path": "/point/database.json"}},
		"another path":     {"dump": map[string]any{"path": "/point/other.dump"}},
	} {
		t.Run(name, func(t *testing.T) {
			image, _, s := restoreWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
				return []*unstructured.Unstructured{liveProcedure(t, frozen, artifacts, map[string]any{"uid": string(frozen.GetUID()), "reason": "r"}), upstreamRuntime()}
			})
			if image != "" || s.Phase != api.Failed || !strings.Contains(s.cause(), "artifact") || !strings.Contains(s.cause(), "replaces") {
				t.Fatalf("%s %+v", image, s)
			}
		})
	}
}

// allEarlier replaces only generations older than the declaring one of the same kind, namespace and name: a frozen
// generation of the same object that is not older, an object of the name created after the point was taken, another
// kind or another name are never replaced, and the artifact refusal holds as for any other replacement.
func TestAllEarlierReplacesOnlyOlderGenerationsOfItsOwnProcedure(t *testing.T) {
	all := map[string]any{"allEarlier": true, "reason": "r"}
	for name, live := range map[string]func(frozen *unstructured.Unstructured) *unstructured.Unstructured{
		"same object, not older": func(f *unstructured.Unstructured) *unstructured.Unstructured {
			l := liveProcedure(t, f, dumpOnly, all)
			l.SetUID(f.GetUID())
			l.SetGeneration(f.GetGeneration())
			l.Object["spec"].(map[string]any)["targetProfileRef"] = "target" // a spec that differs nonetheless
			l.Object["spec"].(map[string]any)["beside"] = "allowed"
			return l
		},
		"another object, created before the point was taken": func(f *unstructured.Unstructured) *unstructured.Unstructured {
			l := liveProcedure(t, f, dumpOnly, all)
			l.SetCreationTimestamp(metav1.NewTime(time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)))
			return l
		},
		"another name": func(f *unstructured.Unstructured) *unstructured.Unstructured {
			l := liveProcedure(t, f, dumpOnly, all)
			l.SetName("postgres-other")
			return l
		},
		"another kind": func(f *unstructured.Unstructured) *unstructured.Unstructured {
			l := liveProcedure(t, f, dumpOnly, all)
			l.SetKind("BackupProcedure")
			l.SetNamespace("shop")
			return l
		},
	} {
		t.Run(name, func(t *testing.T) {
			image, plan, s := restoreWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
				return []*unstructured.Unstructured{live(frozen), upstreamRuntime()}
			})
			if image != "registry.example/pg@"+frozenClient || strings.Contains(plan, "--from-the-replacement") || s.Procedure != nil {
				t.Fatalf("replaced: %s %+v", image, s)
			}
		})
	}
	// an older generation of a recreated object with artifacts the point lacks is refused as any replacement is
	_, _, s := restoreWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
		other := map[string]any{"dump": map[string]any{"path": "/point/other.dump"}}
		return []*unstructured.Unstructured{liveProcedure(t, frozen, other, all), upstreamRuntime()}
	})
	if s.Phase != api.Failed || !strings.Contains(s.cause(), "artifact") {
		t.Fatalf("%+v", s)
	}
}

// A step released with a replacement keeps the plan it was released with: a later change of the live procedure, as a
// rollout of the platform's procedures while the Restore runs makes, neither fails the Restore nor changes what its
// released step runs. The release that reconciles the step again finds its plan as it stored it.
func TestAReleasedStepKeepsItsPlanWhenTheLiveProcedureChangesAfterwards(t *testing.T) {
	r := releaseWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{liveProcedure(t, frozen, dumpOnly, map[string]any{"uid": string(frozen.GetUID()), "reason": "one upstream image per step"}), upstreamRuntime()}
	})
	if !strings.Contains(r.plan, "--from-the-replacement") {
		t.Fatalf("the replacement was not released: %+v", r.status())
	}
	gvr := api.DataSets.GroupVersion().WithResource("clusterbackupprocedures")
	live, err := r.e.platform.Resource(gvr).Get(t.Context(), "postgres", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := live.Object["spec"].(map[string]any)
	spec["actions"].(map[string]any)["restore"].([]any)[0].(map[string]any)["exec"] = []any{"pg_restore", "--from-a-later-rollout"}
	live.SetGeneration(live.GetGeneration() + 1)
	if _, err := r.e.platform.Resource(gvr).Update(t.Context(), live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r.reconcile()
	if s := r.status(); s.Phase == api.Failed {
		t.Fatalf("a change of the live procedure after the release failed the Restore: %+v", s)
	}
	if got := r.stepPlan(); got != r.plan {
		t.Fatalf("the released step's plan changed:\n%s\n%s", r.plan, got)
	}
}

// A step released in a replacement runtime keeps that runtime's image when the live runtime moves to another image
// afterwards: the release that reconciles the step again resolves the image of the runtime its stored plan froze.
func TestAReleasedStepKeepsItsRuntimeWhenTheLiveRuntimeChangesAfterwards(t *testing.T) {
	r := releaseWithLive(t, func(frozen *unstructured.Unstructured) []*unstructured.Unstructured {
		return []*unstructured.Unstructured{liveProcedure(t, frozen, dumpOnly, map[string]any{"uid": string(frozen.GetUID()), "reason": "one upstream image per step"}), upstreamRuntime()}
	})
	if r.image != "registry.example/upstream@"+upstreamDigest {
		t.Fatalf("the replacement runtime was not released: %s %+v", r.image, r.status())
	}
	live, err := r.e.platform.Resource(Runtimes).Get(t.Context(), "upstream", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	live.Object["spec"].(map[string]any)["image"].(map[string]any)["digest"] = "sha256:" + strings.Repeat("d", 64)
	if _, err := r.e.platform.Resource(Runtimes).Update(t.Context(), live, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r.reconcile()
	if s := r.status(); s.Phase == api.Failed {
		t.Fatalf("a change of the live runtime after the release failed the Restore: %+v", s)
	}
	if got := r.stepPlan(); got != r.plan {
		t.Fatal("the released step's plan changed")
	}
}
