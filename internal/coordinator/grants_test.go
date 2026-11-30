package coordinator

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	equality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// withToolGrant makes the env's first capture step bind a grant of a tool's files, a token for the store and a frozen
// copy of the store's data claim, placed as its format says, and gives the namespace those objects.
func withToolGrant(t *testing.T, e *env, audience string) {
	t.Helper()
	mode := int64(0o555)
	grant := object(g, "ClusterBackupGrant", "", "store-tools", map[string]any{"subjects": []any{map[string]any{
		"apiVersion": "platform.example/v1", "kind": "Database",
		"files": map[string]any{
			"config": []any{
				map[string]any{"configMap": "tool-config", "items": []any{map[string]any{"key": "tool.yml", "path": "templates/tool.yml"}}},
				map[string]any{"secret": "tool-secret", "items": []any{map[string]any{"key": "token", "path": "tool/token"}}},
			},
			"observer": []any{map[string]any{"configMap": "tool-config", "items": []any{map[string]any{"key": "observe", "path": "observe", "mode": mode}}}},
		},
		"serviceAccountToken": map[string]any{"audience": audience},
		"volumeSnapshot":      map[string]any{"claim": map[string]any{"nameFrom": "metadata.name", "prefix": "data-", "suffix": "-0"}, "snapshotClassName": "snapshots"},
	}}})
	format := object(g, "ClusterBindingFormat", "", "store-tools", map[string]any{
		"filePaths": map[string]any{"config": "/etc/tool"}, "tokenPath": "/run/secrets/store", "volumePath": "/source",
	})
	for _, o := range []*unstructured.Unstructured{grant, format} {
		gvr := Grants
		if o.GetKind() == "ClusterBindingFormat" {
			gvr = Formats
		}
		if _, err := e.platform.Resource(gvr).Create(t.Context(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	class := "encrypted"
	for _, o := range []any{
		&core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "tool-config"}, Data: map[string]string{"tool.yml": "a: 1", "observe": "#!/bin/sh"}},
		&core.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "tool-secret"}, Data: map[string][]byte{"token": []byte("t")}},
		&core.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "data-orders-0"}, Spec: core.PersistentVolumeClaimSpec{
			StorageClassName: &class, Resources: core.VolumeResourceRequirements{Requests: core.ResourceList{core.ResourceStorage: resource.MustParse("20Gi")}},
		}},
	} {
		var err error
		switch v := o.(type) {
		case *core.ConfigMap:
			_, err = e.kube.CoreV1().ConfigMaps("shop").Create(t.Context(), v, metav1.CreateOptions{})
		case *core.Secret:
			_, err = e.kube.CoreV1().Secrets("shop").Create(t.Context(), v, metav1.CreateOptions{})
		case *core.PersistentVolumeClaim:
			_, err = e.kube.CoreV1().PersistentVolumeClaims("shop").Create(t.Context(), v, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = unstructured.SetNestedField(e.reg.catalog.Procedure.Object, map[string]any{
		"from": "subjectRef", "grantRef": "store-tools", "configRef": "store-tools",
	}, "spec", "captureBindings", "sourceReader")
}

// A capture step's grant of files, a token and a frozen volume reaches its tool container alone: each file group a
// read-only directory of the Job's own copies of the granted Secret and ConfigMap items, the token a projected volume
// of the step's own account for the grant's audience, and the volume a claim restored from a VolumeSnapshot of the
// subject's, read-only. The dispatcher releases the step with that one token, and its end removes the copies.
func TestACaptureStepGetsItsGrantedFilesTokenAndFrozenVolume(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	job := runName(e.get().GetUID(), 1, 1)
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *j.Spec.Suspend {
		t.Fatal("the dispatcher did not release the step with its granted token")
	}
	spec := j.Spec.Template.Spec
	volumes := map[string]core.Volume{}
	for _, v := range spec.Volumes {
		volumes[v.Name] = v
	}
	mounts := map[string]core.VolumeMount{}
	for _, m := range spec.InitContainers[2].VolumeMounts {
		mounts[m.MountPath] = m
	}
	config, ok := mounts["/etc/tool"]
	if !ok || !config.ReadOnly || len(volumes[config.Name].Projected.Sources) != 2 {
		t.Fatalf("config files: %+v %+v", config, volumes[config.Name])
	}
	observer := mounts["/bindings/sourceReader.files/observer"]
	if item := volumes[observer.Name].Projected.Sources[0].ConfigMap.Items[0]; item.Path != "observe" || *item.Mode != 0o555 {
		t.Fatalf("observer: %+v", item)
	}
	tokenMount := mounts["/run/secrets/store"]
	if !tokenMount.ReadOnly || volumes[tokenMount.Name].Projected.Sources[0].ServiceAccountToken.Audience != "store" {
		t.Fatalf("token: %+v %+v", tokenMount, volumes[tokenMount.Name])
	}
	source := mounts["/source"]
	if !source.ReadOnly || !volumes[source.Name].PersistentVolumeClaim.ReadOnly || volumes[source.Name].PersistentVolumeClaim.ClaimName != job+"-source" {
		t.Fatalf("volume: %+v %+v", source, volumes[source.Name])
	}
	for _, c := range append(spec.InitContainers[:2:2], spec.Containers...) {
		for _, m := range c.VolumeMounts {
			if m.Name == tokenMount.Name {
				t.Fatalf("platform container %s mounts the granted token", c.Name)
			}
		}
	}
	copied, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), job+"-files", metav1.GetOptions{})
	if err != nil || copied.Data[fileKey("config", 0, "tool.yml")] != "a: 1" || !*copied.Immutable || copied.OwnerReferences[0].UID != j.UID {
		t.Fatalf("ConfigMap copy %+v, %v", copied, err)
	}
	grant, err := e.kube.CoreV1().Secrets("shop").Get(t.Context(), job+"-grant", metav1.GetOptions{})
	if err != nil || string(grant.Data[fileKey("config", 1, "token")]) != "t" {
		t.Fatalf("Secret copy %+v, %v", grant, err)
	}
	snapshot, err := e.platform.Resource(VolumeSnapshots).Namespace("shop").Get(t.Context(), job+"-source", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := unstructured.NestedString(snapshot.Object, "spec", "source", "persistentVolumeClaimName")
	class, _, _ := unstructured.NestedString(snapshot.Object, "spec", "volumeSnapshotClassName")
	if claimed != "data-orders-0" || class != "snapshots" {
		t.Fatalf("snapshot of %s by %s", claimed, class)
	}
	clone, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), job+"-source", metav1.GetOptions{})
	if err != nil || clone.Spec.DataSource.Name != job+"-source" || *clone.Spec.StorageClassName != "encrypted" || clone.OwnerReferences[0].UID != j.UID {
		t.Fatalf("clone %+v, %v", clone, err)
	}
	// the step's end removes what it was given
	finishCapture(t, e, job)
	if err := e.reconcile(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), job+"-source", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the frozen copy outlived its step: %v", err)
	}
	if _, err := e.platform.Resource(VolumeSnapshots).Namespace("shop").Get(t.Context(), job+"-source", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the snapshot outlived its step: %v", err)
	}
	if _, err := e.kube.CoreV1().ConfigMaps("shop").Get(t.Context(), job+"-files", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the files outlived their step: %v", err)
	}
}

// A grant's token for one of the API server's audiences is refused: a step signs in to a store, never to the cluster.
func TestAGrantsTokenForTheAPIServerIsRefused(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "https://kubernetes.default.svc")
	b := e.get()
	r := e.runner()
	r.APIAudiences = []string{"https://kubernetes.default.svc"}
	for range 3 {
		if err := r.Reconcile(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		b = e.get()
	}
	s := e.status()
	if s.Phase != PhaseFailed || s.Reason != "InvalidDeclaration" || !strings.Contains(s.Message, "API server") {
		t.Fatalf("phase %s %s: %s", s.Phase, s.Reason, s.Message)
	}
}

// finishCapture completes a capture step's Job with its report.
func finishCapture(t *testing.T, e *env, job string) {
	t.Helper()
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	report := `{"result":{"stepDigest":"` + j.Annotations[api.Key("step-digest")] + `","stdout":{"path":"/point/database.dump","bytes":3,"digest":"sha256:` + strings.Repeat("a", 64) + `"}}}`
	if _, err := e.kube.CoreV1().Pods("shop").Create(t.Context(), &core.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-pod", Labels: podLabels(j)},
		Status:     core.PodStatus{ContainerStatuses: []core.ContainerStatus{{Name: "step", State: core.ContainerState{Terminated: &core.ContainerStateTerminated{Message: report}}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	j.Status.Conditions = []batch.JobCondition{{Type: batch.JobComplete, Status: core.ConditionTrue}}
	if _, err := e.kube.BatchV1().Jobs("shop").UpdateStatus(t.Context(), j, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// A step that runs keeps the copies it was given: a later pass reads no source again, so rotating or removing a
// source Secret, ConfigMap or claim meanwhile does not fail it.
func TestARunningStepKeepsItsCopiesWhateverHappensToTheSources(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	_ = e.kube.CoreV1().ConfigMaps("shop").Delete(t.Context(), "tool-config", metav1.DeleteOptions{})
	_ = e.kube.CoreV1().Secrets("shop").Delete(t.Context(), "tool-secret", metav1.DeleteOptions{})
	_ = e.kube.CoreV1().PersistentVolumeClaims("shop").Delete(t.Context(), "data-orders-0", metav1.DeleteOptions{})
	for range 2 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase == PhaseFailed {
		t.Fatalf("a running step failed with its sources: %s", s.Message)
	}
}

// A copy of the step's name that its Job does not own is someone else's: the step refuses it instead of mounting it.
func TestAStepRefusesACopyItsJobDoesNotOwn(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	job := runName(e.get().GetUID(), 1, 1)
	if _, err := e.kube.CoreV1().ConfigMaps("shop").Create(t.Context(), &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: job + "-files"}, Data: map[string]string{fileKey("config", 0, "tool.yml"): "planted"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.reconcile(); err != nil && !strings.Contains(err.Error(), "not the copy") {
			t.Fatal(err)
		}
	}
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), job, metav1.GetOptions{})
	if err == nil && !*j.Spec.Suspend {
		t.Fatal("a step was released with a planted copy")
	}
}

// A binding's directories neither repeat nor nest: they are mounts of one container.
func TestABindingsDirectoriesAreDistinct(t *testing.T) {
	ok := &Binding{Name: "b", Keys: []string{"k"}, Files: []BindingFiles{{Path: "/etc/tool"}}, Token: &TokenGrant{Audience: "a"}, TokenPath: "/run/store", Volume: "v", VolumePath: "/source"}
	if err := distinctMounts(ok); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Binding){
		"a group at the token's":   func(b *Binding) { b.Files[0].Path = "/run/store" },
		"two groups at one":        func(b *Binding) { b.Files = append(b.Files, BindingFiles{Path: "/etc/tool"}) },
		"the volume under a group": func(b *Binding) { b.VolumePath = "/etc/tool/source" },
		"a group under the keys":   func(b *Binding) { b.Files[0].Path = "/bindings/b/files" },
	} {
		b := *ok
		b.Files = []BindingFiles{{Path: "/etc/tool"}}
		change(&b)
		if err := distinctMounts(&b); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// A format that puts two of a binding's directories at one place is refused as a declaration before any Job runs.
func TestAFormatWithCollidingDirectoriesIsRefused(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	f, err := e.platform.Resource(Formats).Get(t.Context(), "store-tools", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(f.Object, "/etc/tool", "spec", "tokenPath")
	if _, err := e.platform.Resource(Formats).Update(t.Context(), f, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseFailed || s.Reason != "InvalidDeclaration" || !strings.Contains(s.Message, "coincide or nest") {
		t.Fatalf("phase %s %s: %s", s.Phase, s.Reason, s.Message)
	}
}

// A step's writable directory that coincides or nests with a granted directory is refused as a declaration before any
// Job runs: the API server refuses two mounts at one path, and kubelet cannot make a mount point in a read-only one.
func TestAWritablePathInsideAGrantedDirectoryIsRefused(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	actions, _, _ := unstructured.NestedSlice(e.reg.catalog.Procedure.Object, "spec", "actions", "capture")
	first := actions[0].(map[string]any)
	first["writablePaths"] = []any{"/etc/tool/cache"}
	_ = unstructured.SetNestedSlice(e.reg.catalog.Procedure.Object, actions, "spec", "actions", "capture")
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if s := e.status(); s.Phase != PhaseFailed || s.Reason != "InvalidDeclaration" || !strings.Contains(s.Message, "coincide or nest") {
		t.Fatalf("phase %s %s: %s", s.Phase, s.Reason, s.Message)
	}
}

// A step's own writable directories may nest: each is an empty directory, so a mount point inside one is writable.
// Only a granted directory must stay apart from them.
func TestNestedWritablePathsOfABoundStepAreAllowed(t *testing.T) {
	b := &Binding{Name: "source", Secret: "s", Keys: []string{"k"}, Files: []BindingFiles{{Group: "config", Path: "/etc/tool"}}}
	if err := distinctMounts(b, "/srv/app/config", "/srv/app/config/cache", "/var/log"); err != nil {
		t.Fatal(err)
	}
	for _, writable := range []string{"/etc/tool", "/etc/tool/cache", "/etc", "/bindings/source"} {
		if err := distinctMounts(b, writable); err == nil {
			t.Errorf("%s: no refusal", writable)
		}
	}
}

// A run that binds a frozen copy of a claim runs where that copy can be attached: a volume restored from a snapshot
// stays in the source volume's zone, and the run volume is provisioned where the run's first Pod lands. So every step
// Pod of such a run, from the first, requires the source volume's node affinity, even a step that binds nothing; the
// Job of a run without a frozen copy requires nothing.
func TestARunThatFreezesAClaimRunsInTheClaimsZone(t *testing.T) {
	e := newEnv(t)
	withToolGrant(t, e, "store")
	zone := core.NodeSelectorTerm{MatchExpressions: []core.NodeSelectorRequirement{{Key: "topology.kubernetes.io/zone", Operator: core.NodeSelectorOpIn, Values: []string{"zone-b"}}}}
	if _, err := e.kube.CoreV1().PersistentVolumes().Create(t.Context(), &core.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-orders"},
		Spec:       core.PersistentVolumeSpec{NodeAffinity: &core.VolumeNodeAffinity{Required: &core.NodeSelector{NodeSelectorTerms: []core.NodeSelectorTerm{zone}}}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	claim, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Get(t.Context(), "data-orders-0", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	claim.Spec.VolumeName = "pv-orders"
	if _, err := e.kube.CoreV1().PersistentVolumeClaims("shop").Update(t.Context(), claim, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// the first step binds nothing; the second binds the grant with the frozen copy
	capture, _, _ := unstructured.NestedSlice(e.reg.catalog.Procedure.Object, "spec", "actions", "capture")
	first, second := capture[0].(map[string]any), capture[1].(map[string]any)
	delete(first, "bind")
	second["bind"] = "sourceReader"
	_ = unstructured.SetNestedSlice(e.reg.catalog.Procedure.Object, []any{first, second}, "spec", "actions", "capture")
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), runName(e.get().GetUID(), 1, 1), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	a := j.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil ||
		!equality.Semantic.DeepEqual(a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms, []core.NodeSelectorTerm{zone}) {
		t.Fatalf("the run's first Job does not require the frozen claim's zone: %+v", a)
	}
}

// Without a frozen copy a run's Jobs require no node.
func TestARunWithoutAFrozenClaimRequiresNoNode(t *testing.T) {
	e := newEnv(t)
	for range 3 {
		if err := e.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	j, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), runName(e.get().GetUID(), 1, 1), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a := j.Spec.Template.Spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Fatalf("a run without a frozen claim requires a node: %+v", a)
	}
}
