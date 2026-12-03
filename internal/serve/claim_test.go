package serve

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"

	auth "k8s.io/api/authentication/v1"
	coord "k8s.io/api/coordination/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func TestClaimOnlyAuthorizedPodOnce(t *testing.T) {
	pin := "sha256:" + strings.Repeat("a", 64)
	now := time.Now().UTC()
	for _, tc := range []string{"ok", "account", "owner", "uid", "unbound", "expired", "digest", "deleting", "held", "race", "exposed", "ephemeral",
		"pending-past-expiry", "started-long-ago", "unstarted-past-expiry"} {
		t.Run(tc, func(t *testing.T) {
			self := auth.UserInfo{Username: "system:serviceaccount:execution:attempt", Extra: map[string]auth.ExtraValue{
				"authentication.kubernetes.io/pod-name": {"worker"}, "authentication.kubernetes.io/pod-uid": {"pod-id"},
			}}
			controller := true
			no := false
			pod := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "execution", UID: "pod-id", OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", UID: "job-id", Controller: &controller}}},
				Spec: core.PodSpec{ServiceAccountName: "attempt", AutomountServiceAccountToken: &no, RestartPolicy: core.RestartPolicyNever}}
			lease := &coord.Lease{ObjectMeta: metav1.ObjectMeta{Name: "ticket", Namespace: "journal", ResourceVersion: "1", Annotations: map[string]string{
				api.Key("account"): self.Username, api.Key("job-uid"): "job-id", api.Key("step-digest"): pin, api.Key("expires-at"): now.Add(time.Minute).Format(time.RFC3339Nano),
			}}}
			switch tc {
			case "exposed", "ephemeral":
				pod.Spec.Volumes = []core.Volume{{Name: "claim-api", VolumeSource: core.VolumeSource{Projected: &core.ProjectedVolumeSource{Sources: []core.VolumeProjection{{ServiceAccountToken: &core.ServiceAccountTokenProjection{Path: "token"}}}}}}}
				mounts := []core.VolumeMount{{Name: "claim-api", MountPath: "/tmp/projection"}}
				if tc == "exposed" {
					pod.Spec.Containers = []core.Container{{VolumeMounts: mounts}}
				} else {
					pod.Spec.EphemeralContainers = []core.EphemeralContainer{{EphemeralContainerCommon: core.EphemeralContainerCommon{VolumeMounts: mounts}}}
				}
			case "account":
				self.Username = "system:serviceaccount:execution:other"
			case "owner":
				pod.OwnerReferences[0].UID = "different"
			case "uid":
				pod.UID = "new"
			case "unbound":
				delete(self.Extra, "authentication.kubernetes.io/pod-uid")
			case "expired":
				lease.Annotations[api.Key("expires-at")] = now.Format(time.RFC3339Nano)
			case "pending-past-expiry":
				// approved 36 minutes ago, Pending until its Pod started a minute ago: the claim measures from the start
				lease.Annotations[api.Key("expires-at")] = now.Add(-26 * time.Minute).Format(time.RFC3339Nano)
				pod.Status.StartTime = &metav1.Time{Time: now.Add(-time.Minute)}
			case "started-long-ago":
				// started more than an approval's lifetime ago and past its expiry: refused
				lease.Annotations[api.Key("expires-at")] = now.Add(-26 * time.Minute).Format(time.RFC3339Nano)
				pod.Status.StartTime = &metav1.Time{Time: now.Add(-dispatch.ApprovalLifetime)}
			case "unstarted-past-expiry":
				lease.Annotations[api.Key("expires-at")] = now.Add(-time.Second).Format(time.RFC3339Nano)
			case "digest":
				lease.Annotations[api.Key("step-digest")] = "other"
			case "deleting":
				pod.DeletionTimestamp = &metav1.Time{Time: now}
			case "held":
				other := "prior"
				lease.Spec.HolderIdentity = &other
			}
			k := fake.NewSimpleClientset(pod, lease)
			k.PrependReactor("create", "selfsubjectreviews", func(kt.Action) (bool, runtime.Object, error) {
				return true, &auth.SelfSubjectReview{Status: auth.SelfSubjectReviewStatus{UserInfo: self}}, nil
			})
			if tc == "race" {
				k.PrependReactor("update", "leases", func(kt.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("resource version changed")
				})
			}
			acquire := func() error {
				return claimStep(context.Background(), claimAPI.Kube(k), "journal", "ticket", pin, func() time.Time { return now })
			}
			if err := acquire(); (err == nil) != (tc == "ok" || tc == "pending-past-expiry") {
				t.Fatalf("claim: %v", err)
			}
			if tc == "ok" {
				got, err := k.CoordinationV1().Leases("journal").Get(context.Background(), "ticket", metav1.GetOptions{})
				if err != nil || got.Spec.HolderIdentity == nil || *got.Spec.HolderIdentity != "pod-id" || got.Spec.AcquireTime == nil {
					t.Fatalf("journal: %#v, %v", got, err)
				}
				if acquire() == nil {
					t.Fatal("accepted repeated claim")
				}
			}
		})
	}
}
