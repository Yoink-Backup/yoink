package dispatch

import (
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A protected provisioner, separate from dispatch, owns all values in this test Secret.
func TestCaptureGrantBindsExactSecretToOneJobAndSource(t *testing.T) {
	digest := "sha256:" + strings.Repeat("1", 64)
	step := procedure.Step{Phase: "capture", Grant: procedure.Grant{From: "subjectRef", GrantRef: "read-database", ConfigRef: "database-env"}}
	ref := &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "run-reader"}, Key: "account"}
	for _, scenario := range []string{"approved", "no pin", "rotated", "mutable", "wrong owner", "wrong source", "grant changed", "extra key", "claim reads grant", "done reads grant", "whole secret", "optional key", "wrong secret"} {
		t.Run(scenario, func(t *testing.T) {
			a := Approval{SubjectUID: "source-uid", StepDigest: digest, GrantSecret: &PinnedObject{Name: "run-reader", UID: "secret-uid", ResourceVersion: "7"}}
			a.Job.Name = "capture"
			a.Job.Namespace = "execution"
			a.Job.UID = "job-uid"
			pod := &a.Job.Spec.Template.Spec
			pod.InitContainers = []core.Container{{Name: ClaimContainer}, {Name: "capture-1", Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", digest},
				Env: []core.EnvVar{{Name: "DB_USER", ValueFrom: &core.EnvVarSource{SecretKeyRef: ref.DeepCopy()}}}}}
			pod.Containers = []core.Container{{Name: DoneContainer}}
			s := &core.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "run-reader", Namespace: "execution", UID: "secret-uid", ResourceVersion: "7",
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "capture", UID: "job-uid"}},
					Annotations: map[string]string{
						api.Key("step-digest"): digest, api.Key("grant-ref"): "read-database",
						api.Key("grant-config-ref"): "database-env", api.Key("grant-source-uid"): "source-uid",
					},
				},
				Type: core.SecretTypeOpaque, Immutable: new(true), Data: map[string][]byte{"account": []byte("fixture")},
			}
			switch scenario {
			case "no pin":
				a.GrantSecret = nil
			case "rotated":
				s.ResourceVersion = "8"
			case "mutable":
				s.Immutable = new(false)
			case "wrong owner":
				s.OwnerReferences[0].UID = "different"
			case "wrong source":
				s.Annotations[api.Key("grant-source-uid")] = "different"
			case "grant changed":
				s.Annotations[api.Key("grant-ref")] = "different"
			case "extra key":
				s.Data["unneeded"] = []byte("fixture")
			case "claim reads grant":
				pod.InitContainers[0].Env = pod.InitContainers[1].Env
			case "done reads grant":
				pod.Containers[0].Env = pod.InitContainers[1].Env
			case "whole secret":
				pod.InitContainers[1].EnvFrom = []core.EnvFromSource{{SecretRef: &core.SecretEnvSource{LocalObjectReference: ref.LocalObjectReference}}}
			case "optional key":
				pod.InitContainers[1].Env[0].ValueFrom.SecretKeyRef.Optional = new(true)
			case "wrong secret":
				pod.InitContainers[1].Env[0].ValueFrom.SecretKeyRef.Name = "other"
			}
			client := fake.NewSimpleClientset(s)
			err := a.checkGrantSecret(t.Context(), client, step)
			if (err == nil) != (scenario == "approved") {
				t.Fatalf("unexpected result %v", err)
			}
		})
	}
}

// An into step writes into its target through a grant on the target, whose UID the approval names; it is a Restore's
// step, which names its point's identity, and only it binds a target.
func TestAnIntoStepsGrantIsOnItsTarget(t *testing.T) {
	digest := "sha256:" + strings.Repeat("2", 64)
	for _, tc := range []struct {
		name, phase, from string
		ok                bool
	}{
		{"into its target", "into", "target", true},
		{"into the data set's store", "into", "subjectRef", false},
		{"a capture of a target", "capture", "target", false},
		{"a prepare of a target", "prepare", "target", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := procedure.Step{Phase: tc.phase, Grant: procedure.Grant{From: tc.from, GrantRef: "owner-writer", ConfigRef: "libpq"}}
			a := Approval{SubjectUID: "target-uid", StepDigest: digest, GrantSecret: &PinnedObject{Name: "run-writer", UID: "secret-uid", ResourceVersion: "3"}}
			a.Job.Name, a.Job.Namespace, a.Job.UID = "into", "shop", "job-uid"
			ref := &core.SecretKeySelector{LocalObjectReference: core.LocalObjectReference{Name: "run-writer"}, Key: "password"}
			a.Job.Spec.Template.Spec.InitContainers = []core.Container{{Name: "into-1", Command: []string{"/tools/yoink"}, Args: []string{"procedure-step", "--digest", digest},
				Env: []core.EnvVar{{Name: "PGPASSWORD", ValueFrom: &core.EnvVarSource{SecretKeyRef: ref}}}}}
			s := &core.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "run-writer", Namespace: "shop", UID: "secret-uid", ResourceVersion: "3",
					OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "into", UID: "job-uid"}},
					Annotations: map[string]string{api.Key("step-digest"): digest, api.Key("grant-ref"): "owner-writer",
						api.Key("grant-config-ref"): "libpq", api.Key("grant-source-uid"): "target-uid"},
				},
				Type: core.SecretTypeOpaque, Immutable: new(true), Data: map[string][]byte{"password": []byte("fixture")},
			}
			err := a.checkGrantSecret(t.Context(), fake.NewSimpleClientset(s), step)
			if (err == nil) != tc.ok {
				t.Fatalf("want ok=%v, got %v", tc.ok, err)
			}
			if tc.phase == "into" && !ofRestore(step) {
				t.Fatal("an into step is a Restore's")
			}
		})
	}
}
