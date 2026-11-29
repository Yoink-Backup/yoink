package dispatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func TestStepDispatchReconcilesOnlyTheOriginalApproval(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	image := "registry.example/tool@" + pin
	suspended, token, deadline := true, false, int64(60)
	now := time.Now().UTC()
	job := batch.Job{TypeMeta: metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"}, ObjectMeta: metav1.ObjectMeta{Namespace: "execution", Name: "test", UID: "original", ResourceVersion: "42"}}
	job.Spec.Suspend, job.Spec.ActiveDeadlineSeconds = &suspended, &deadline
	job.Spec.Template.Spec = core.PodSpec{
		ServiceAccountName: "attempt", AutomountServiceAccountToken: &token, RestartPolicy: core.RestartPolicyNever,
		InitContainers: stepInits(image, pin, core.ResourceRequirements{}), Containers: doneContainers(image),
	}
	a := Approval{Version: 1, Cluster: "cluster", SubjectUID: "subject", Job: job, Steps: oneStep(pin), StepDigest: GroupDigest(pin), Journal: "journal", Ticket: "ticket", ExpiresAt: now.Add(time.Minute)}
	step := procedure.Step{Version: 2, RuntimeDigest: pin, DataSetName: "orders", DataSetNamespace: "shop", DataSetUID: "ds", DataSetGeneration: 7}
	if err := a.Validate([]procedure.Step{step}); err != nil {
		t.Fatal(err)
	}
	other := step
	other.RuntimeDigest = "sha256:" + strings.Repeat("b", 64)
	if a.Validate([]procedure.Step{other}) == nil {
		t.Fatal("accepted a different native runtime")
	}
	for _, scenario := range []string{"normal", "lost Job update", "unrelated ticket", "claimed ticket", "replaced Job", "template changed", "expired", "source replaced", "already running"} {
		t.Run(scenario, func(t *testing.T) {
			j := job.DeepCopy()
			objects := []runtime.Object{j}
			source := enrollment.RestoreSource{Cluster: a.Cluster, SubjectUID: "subject", DataSetUID: "ds", DataSetGeneration: 7}
			at := now
			switch scenario {
			case "unrelated ticket":
				objects = append(objects, &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: a.Ticket, Namespace: a.Journal}})
			case "replaced Job":
				j.UID = "other"
			case "template changed":
				j.Spec.Template.Spec.Containers[0].Args = []string{"different"}
			case "expired":
				at = a.ExpiresAt
			case "source replaced":
				source.SubjectUID = "new"
			case "already running":
				released := false
				j.Spec.Suspend = &released
			}
			client := fake.NewSimpleClientset(objects...)
			failOnce := scenario == "lost Job update" || scenario == "claimed ticket"
			client.PrependReactor("update", "jobs", func(kt.Action) (bool, runtime.Object, error) {
				if failOnce {
					failOnce = false
					return true, nil, errors.New("API connection lost")
				}
				return false, nil, nil
			})
			dispatch := func() error {
				return a.Release(t.Context(), client, pin, []procedure.Step{step}, func(_ context.Context, ns, name string) (enrollment.RestoreSource, error) {
					if ns != "shop" || name != "orders" {
						t.Fatal(ns, name)
					}
					return source, nil
				}, func() time.Time { return at })
			}
			err := dispatch()
			if scenario == "lost Job update" || scenario == "claimed ticket" {
				if err == nil {
					t.Fatal("unexpected release")
				}
				if scenario == "claimed ticket" {
					leases := client.CoordinationV1().Leases(a.Journal)
					l, err := leases.Get(t.Context(), a.Ticket, metav1.GetOptions{})
					if err != nil {
						t.Fatal(err)
					}
					holder := "prior-pod"
					l.Spec.HolderIdentity = &holder
					if _, err = leases.Update(t.Context(), l, metav1.UpdateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				err = dispatch()
			}
			success := scenario == "normal" || scenario == "lost Job update"
			if (err == nil) != success {
				t.Fatal(err)
			}
			r, err := client.BatchV1().Jobs(job.Namespace).Get(t.Context(), job.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !success {
				if r.Annotations[api.Key("dispatch-approval")] != "" {
					t.Fatal("released a changed or spent approval")
				}
				return
			}
			if *r.Spec.Suspend || r.Annotations[api.Key("dispatch-approval")] != pin {
				t.Fatal("Job has no matching release")
			}
			before := len(client.Actions())
			if err = dispatch(); err != nil {
				t.Fatal(err)
			}
			for _, action := range client.Actions()[before:] {
				if action.GetVerb() != "get" {
					t.Fatal("redispatched", action.GetVerb())
				}
			}
		})
	}
}

func TestARestoreStepIsReleasedIntoTheCurrentDataSetOfItsPointsIdentity(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	image := "registry.example/tool@" + pin
	suspended, token, deadline := true, false, int64(60)
	now := time.Now().UTC()
	job := batch.Job{TypeMeta: metav1.TypeMeta{Kind: "Job", APIVersion: "batch/v1"}, ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "test", UID: "original", ResourceVersion: "42"}}
	job.Spec.Suspend, job.Spec.ActiveDeadlineSeconds = &suspended, &deadline
	job.Spec.Template.Spec = core.PodSpec{
		ServiceAccountName: "attempt", AutomountServiceAccountToken: &token, RestartPolicy: core.RestartPolicyNever,
		InitContainers: stepInits(image, pin, core.ResourceRequirements{}), Containers: doneContainers(image),
	}
	identity := enrollment.Identity{Cluster: "cluster", Namespace: "shop", APIVersion: "platform.example/v1", Kind: "Database", Name: "orders"}
	// the point's step froze the earlier registration: its DataSet and store UIDs and generation
	a := Approval{Version: 1, Cluster: "cluster", SubjectUID: "earlier-store", Identity: &identity, Job: job, Steps: oneStep(pin), StepDigest: GroupDigest(pin), Journal: "journal", Ticket: "ticket", ExpiresAt: now.Add(time.Minute)}
	step := procedure.Step{Version: 2, Phase: "restore", RuntimeDigest: pin, DataSetName: "orders", DataSetNamespace: "shop", DataSetUID: "earlier", DataSetGeneration: 2}
	if err := a.Validate([]procedure.Step{step}); err != nil {
		t.Fatal(err)
	}
	unnamed := a
	unnamed.Identity = nil
	if unnamed.Validate([]procedure.Step{step}) == nil {
		t.Fatal("a restore step's approval names its point's identity")
	}
	capture := step
	capture.Phase = "capture"
	if a.Validate([]procedure.Step{capture}) == nil {
		t.Fatal("a capture's approval names no point's identity")
	}
	for _, tc := range []struct {
		name    string
		current enrollment.Identity
		cluster string
		allowed bool
	}{
		{"a recreated store of the point's identity", identity, "cluster", true},
		{"another store of the same DataSet name", enrollment.Identity{Cluster: "cluster", Namespace: "shop", APIVersion: "platform.example/v1", Kind: "Database", Name: "invoices"}, "cluster", false},
		{"another kind", enrollment.Identity{Cluster: "cluster", Namespace: "shop", APIVersion: "platform.example/v1", Kind: "Cache", Name: "orders"}, "cluster", false},
		{"another cluster", identity, "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(job.DeepCopy())
			source := enrollment.RestoreSource{Cluster: tc.cluster, SubjectUID: "recreated-store", DataSetUID: "recreated", DataSetGeneration: 1, Identity: tc.current}
			err := a.Release(t.Context(), client, pin, []procedure.Step{step}, func(context.Context, string, string) (enrollment.RestoreSource, error) { return source, nil }, func() time.Time { return now })
			if (err == nil) != tc.allowed {
				t.Fatalf("want released=%v, got %v", tc.allowed, err)
			}
		})
	}
}

// A step's container may mount the one token its grant gives it: a volume of that token alone, for the approved
// audience, read-only, in the init containers that run the steps. Any other projected token outside the claim, a
// writable mount, another init container's or the done container's mount, or another audience exposes credentials.
func TestOnlyTheGrantedTokenReachesTheSteps(t *testing.T) {
	token := func(audience string) core.Volume {
		expiry := int64(600)
		return core.Volume{Name: "tool-token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
			{ServiceAccountToken: &core.ServiceAccountTokenProjection{Audience: audience, ExpirationSeconds: &expiry, Path: "token"}},
		}}}}
	}
	step := func(name string) core.Container {
		return core.Container{Name: name, Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", "sha256:x"}}
	}
	pod := func(v core.Volume, readOnly bool, in string) core.PodSpec {
		mount := []core.VolumeMount{{Name: v.Name, MountPath: "/run/store", ReadOnly: readOnly}}
		spec := core.PodSpec{Volumes: []core.Volume{v}, Containers: []core.Container{{Name: DoneContainer}},
			InitContainers: []core.Container{{Name: ClaimContainer}, {Name: InstallContainer}, step("capture-1"), step("capture-2")}}
		switch in {
		case "steps":
			spec.InitContainers[2].VolumeMounts, spec.InitContainers[3].VolumeMounts = mount, mount
		case "install":
			spec.InitContainers[1].VolumeMounts = mount
		case "done":
			spec.Containers[0].VolumeMounts = mount
		}
		return spec
	}
	if ExposesClaimCredentials(pod(token("store"), true, "steps"), "store") {
		t.Fatal("the granted token was refused")
	}
	mixed := token("store")
	mixed.Projected.Sources = append(mixed.Projected.Sources, core.VolumeProjection{ConfigMap: &core.ConfigMapProjection{LocalObjectReference: core.LocalObjectReference{Name: "kube-root-ca.crt"}}})
	for name, spec := range map[string]core.PodSpec{
		"no grant":             pod(token("store"), true, "steps"),
		"another audience":     pod(token("other"), true, "steps"),
		"the API server's":     pod(token(""), true, "steps"),
		"a writable mount":     pod(token("store"), false, "steps"),
		"the install's":        pod(token("store"), true, "install"),
		"the done container's": pod(token("store"), true, "done"),
		"a token beside a CA":  pod(mixed, true, "steps"),
	} {
		audience := "store"
		if name == "no grant" {
			audience = ""
		}
		if !ExposesClaimCredentials(spec, audience) {
			t.Fatalf("%s: not refused", name)
		}
	}
}

// Only the claim mounts the account's own token: no init container after it.
func TestTheAccountsTokenIsTheClaimsAlone(t *testing.T) {
	expiry := int64(600)
	spec := core.PodSpec{
		Volumes: []core.Volume{{Name: "token", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{
			{ServiceAccountToken: &core.ServiceAccountTokenProjection{ExpirationSeconds: &expiry, Path: "token"}},
		}}}}},
		InitContainers: []core.Container{{Name: ClaimContainer, VolumeMounts: []core.VolumeMount{{Name: "token", MountPath: "/t", ReadOnly: true}}}, {Name: InstallContainer}},
		Containers:     []core.Container{{Name: DoneContainer}},
	}
	if tokenBeyondClaim(spec, "store") {
		t.Fatal("the claim's token was refused")
	}
	spec.InitContainers[1].VolumeMounts = []core.VolumeMount{{Name: "token", MountPath: "/t", ReadOnly: true}}
	if !tokenBeyondClaim(spec, "store") {
		t.Fatal("an install's token passed")
	}
}
