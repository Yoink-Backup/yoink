package coordinator

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

func dynfakeWith(t *testing.T, objs ...kruntime.Object) *dynfake.FakeDynamicClient {
	t.Helper()
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		Runtimes: "ClusterBackupRuntimeList", NamespacedRuntimes: "BackupRuntimeList",
	}, objs...)
}

var (
	frozenClient = "sha256:" + strings.Repeat("e", 64)
	fixedClient  = "sha256:" + strings.Repeat("a", 64)
)

// liveClient is the cluster's runtime postgres-client now: a fixed image, which may name the frozen one it replaces.
func liveClient(replaces ...string) *unstructured.Unstructured {
	var listed []any
	for _, d := range replaces {
		listed = append(listed, map[string]any{"digest": d, "reason": "its verify compared owner comments"})
	}
	spec := map[string]any{"image": map[string]any{
		"digest": fixedClient, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/pg-fixed"}},
	}}
	if listed != nil {
		spec["replaces"] = listed
	}
	return object(g, "ClusterBackupRuntime", "", "postgres-client", spec)
}

// restoreStepImage runs a restore test up to its restore step's release and returns that step's runtime image and its
// status.
func restoreStepImage(t *testing.T, live *unstructured.Unstructured) (string, api.Step) {
	t.Helper()
	e, restore, cat := restoreEnv(t)
	if _, err := e.platform.Resource(Runtimes).Create(t.Context(), live, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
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
	reconcile()
	finishJob(t, e, ns, shortName(uid, "fetch"), "fetch", map[string]any{"result": map[string]any{"point": point, "run": "20261127t120000z", "files": 1}}, false)
	reconcile()
	pod, err := e.kube.CoreV1().Pods(ns).Get(t.Context(), shortName(uid, "target-postgres"), metav1.GetOptions{})
	if err != nil {
		b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
		t.Fatal(err, b.Object["status"])
	}
	serviceUp(t, pod)
	if _, err := e.kube.CoreV1().Pods(ns).UpdateStatus(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reconcile()
	job, err := e.kube.BatchV1().Jobs(ns).Get(t.Context(), shortName(uid, "r1"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := e.platform.Resource(Restores).Namespace(ns).Get(t.Context(), restore.GetName(), metav1.GetOptions{})
	var s restoreStatus
	_ = api.Decode(b.Object, &s, "status")
	var step api.Step
	for _, x := range s.Steps {
		if x.Name == "restore-1" {
			step = x
		}
	}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "restore-1" {
			return c.Image, step
		}
	}
	t.Fatal("the step Job has no step container")
	return "", step
}

// A point runs the runtime its catalog froze, whatever the cluster runs now: its restore reads the point's format with
// the tools that wrote it.
func TestAPointRunsItsFrozenRuntime(t *testing.T) {
	image, step := restoreStepImage(t, liveClient())
	if image != "registry.example/pg@"+frozenClient || step.Runtime != nil {
		t.Fatalf("a runtime that names no replacement leaves the frozen one: %s %+v", image, step.Runtime)
	}
}

// A runtime the cluster's runtime of the same name declares replaced (spec.replaces: a defect found later, such as a
// verifier bug) is never run again: every step of a point frozen with it runs the replacement, and the step records
// which image ran instead of which, and why, so a fixed bug keeps no good point unrestorable.
func TestADeclaredReplacementRunsInPlaceOfTheFrozenRuntime(t *testing.T) {
	image, step := restoreStepImage(t, liveClient(frozenClient))
	if image != "registry.example/pg-fixed@"+fixedClient {
		t.Fatalf("the replacement runs: %s", image)
	}
	if r := step.Runtime; r == nil || r.Digest != fixedClient || r.Replaces != frozenClient || !strings.Contains(r.Reason, "owner comments") {
		t.Fatalf("the step records the replacement: %+v", step.Runtime)
	}
}

// A replacement is the runtime's own: another runtime frozen with the same image keeps running it, and the live
// object's volatile metadata never reaches the step's plan, which is the declaration as the catalog projects it.
func TestAReplacementIsItsRuntimesOwnAndProjected(t *testing.T) {
	live := liveClient(frozenClient)
	live.SetUID("uid-live")
	live.SetGeneration(3)
	live.SetResourceVersion("4711")
	live.SetLabels(map[string]string{"touched": "by-a-controller"})
	live.Object["status"] = map[string]any{"observed": true}
	r := &Runner{Platform: coordinatorAPI.Dynamic(dynfakeWith(t, live))}
	other := object(g, "ClusterBackupRuntime", "", "other-tools", map[string]any{"image": map[string]any{"digest": frozenClient}})
	client := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{"image": map[string]any{"digest": frozenClient}})
	found, err := r.runtimeReplacements(t.Context(), enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{client, other}})
	if err != nil {
		t.Fatal(err)
	}
	replacements := found
	if len(replacements) != 1 {
		t.Fatalf("only the declaring runtime is replaced: %v", replacements)
	}
	for key, rp := range replacements {
		if key.Name != "postgres-client" || key.Digest != frozenClient {
			t.Fatalf("keyed by the runtime and its frozen image: %+v", key)
		}
		if rp.Runtime.GetResourceVersion() != "" || rp.Runtime.GetLabels() != nil || rp.Runtime.Object["status"] != nil || rp.Runtime.GetUID() != "uid-live" {
			t.Fatalf("the replacement is projected as a frozen declaration: %+v", rp.Runtime.Object)
		}
	}
}

// A recovery service of a point runs the image its catalog froze, unless the live runtime of the same kind and name
// declares that image replaced: then it runs the live runtime's image, as the point's steps do, so a replaced image
// need not stay available for its points' services.
func TestARecoveryServiceRunsTheImageThatReplacesItsFrozenOne(t *testing.T) {
	frozen := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{"image": map[string]any{
		"digest": frozenClient, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/pg-old"}},
	}})
	var svc ServiceSpec
	svc.RuntimeRef.Kind, svc.RuntimeRef.Name = "ClusterBackupRuntime", "postgres-client"
	c := enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{frozen}}
	for name, tc := range map[string]struct {
		live *unstructured.Unstructured
		want string
	}{
		"replaced":     {liveClient(frozenClient), "registry.example/pg-fixed@" + fixedClient},
		"not replaced": {liveClient(), "registry.example/pg-old@" + frozenClient},
	} {
		t.Run(name, func(t *testing.T) {
			r := &Runner{Platform: dynfakeWith(t, tc.live)}
			if image, err := r.serviceImage(t.Context(), c, "shop", "ClusterRecoveryService", svc); err != nil || image != tc.want {
				t.Fatalf("%q %v", image, err)
			}
		})
	}
	// without a live runtime the frozen image runs
	if image, err := (&Runner{Platform: dynfakeWith(t)}).serviceImage(t.Context(), c, "shop", "ClusterRecoveryService", svc); err != nil || image != "registry.example/pg-old@"+frozenClient {
		t.Fatalf("%q %v", image, err)
	}
}

// A runtime whose image stayed but whose declaration changed (its files, its path) replaces its own earlier
// declarations when it names its own image in spec.replaces: a point frozen with the same image and another spec runs
// the live declaration, files included, and records it; a point frozen with exactly the live spec runs as frozen.
func TestARuntimeReplacesItsEarlierSpecsOfTheSameImage(t *testing.T) {
	live := object(g, "ClusterBackupRuntime", "", "postgres-client", map[string]any{
		"image":    map[string]any{"digest": frozenClient, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": "registry.example/pg"}, map[string]any{"recoveryBundle": true}}},
		"files":    map[string]any{"mountPath": "/procedure", "items": map[string]any{"restore.sh": "#!/bin/sh\necho fixed\n"}},
		"replaces": []any{map[string]any{"digest": frozenClient, "reason": "the restore script reads the run's ID from the point"}},
	})
	image, step := restoreStepImage(t, live)
	if image != "registry.example/pg@"+frozenClient {
		t.Fatalf("the same image runs: %s", image)
	}
	if r := step.Runtime; r == nil || r.Digest != frozenClient || r.Replaces != frozenClient || !strings.Contains(r.Reason, "run's ID") {
		t.Fatalf("the step records that the live declaration replaced the frozen one: %+v", step.Runtime)
	}
	projected, err := enrollment.ProjectDeclaration(live)
	if err != nil {
		t.Fatal(err)
	}
	ran, _ := procedure.SpecDigest(projected)
	if r := step.Runtime; r.Spec != ran || r.ReplacesSpec == "" || r.ReplacesSpec == r.Spec {
		t.Fatalf("the step records the digests of the declaration that ran and of the frozen one: %+v", step.Runtime)
	}
	r := &Runner{Platform: coordinatorAPI.Dynamic(dynfakeWith(t, live.DeepCopy()))}
	same, err := enrollment.ProjectDeclaration(live)
	if err != nil {
		t.Fatal(err)
	}
	found, err := r.runtimeReplacements(t.Context(), enrollment.CaptureCatalog{Runtimes: []*unstructured.Unstructured{same}})
	if err != nil || len(found) != 0 {
		t.Fatalf("a point frozen with the live spec itself needs no replacement: %v %v", found, err)
	}
}
