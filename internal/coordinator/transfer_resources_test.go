package coordinator

import (
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The seal, the stream server and the fetch with its server run at the bounds the coordinator names for its transfer
// workers, and at TransferResources when it names none.
func TestTheTransferWorkersRunAtTheTransferBounds(t *testing.T) {
	owner := metav1.OwnerReference{UID: "uid-run"}
	image := "registry.example/yoink@sha256:" + "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"
	point := "sha256:" + "ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12ab12"
	larger := bounds("100m", "128Mi", "500m", "3Gi")
	for _, given := range []*core.ResourceRequirements{nil, &larger} {
		want := TransferResources
		if given != nil {
			want = *given
		}
		seal, err := SealJob{Namespace: "shop", Name: "seal", Owner: owner, PlatformImage: image, Broker: "http://broker", Backup: "b", Deadline: time.Hour, Resources: given}.Build()
		if err != nil {
			t.Fatal(err)
		}
		stream, err := StreamJob{Namespace: "shop", Name: "stream", Owner: owner, PlatformImage: image, Broker: "http://broker", Backup: "b", Compression: []byte(`{}`),
			Deadline: time.Hour, Resources: given}.Build()
		if err != nil {
			t.Fatal(err)
		}
		fetch, err := FetchJob{Namespace: "shop", Name: "fetch", Owner: owner, PlatformImage: image, Broker: "http://broker", Point: point, Deadline: time.Hour, Resources: given}.Build()
		if err != nil {
			t.Fatal(err)
		}
		sameBounds(t, "seal", seal.Spec.Template.Spec.Containers[0].Resources, want)
		sameBounds(t, "stream server", stream.Spec.Template.Spec.Containers[0].Resources, want)
		sameBounds(t, "fetch", fetch.Spec.Template.Spec.InitContainers[0].Resources, want)
		sameBounds(t, "fetch's server", fetch.Spec.Template.Spec.Containers[0].Resources, want)
	}
}

// A runner whose transfer workers have other bounds fetches a point at them.
func TestARestoreFetchesAtTheRunnersTransferBounds(t *testing.T) {
	e, restore, cat := restoreEnv(t)
	larger := bounds("100m", "128Mi", "500m", "3Gi")
	r := e.runner()
	r.Catalogs, r.TransferResources = cat, larger
	if err := r.ReconcileRestore(t.Context(), restore); err != nil {
		t.Fatal(err)
	}
	fetch, err := e.kube.BatchV1().Jobs("shop").Get(t.Context(), shortName(string(restore.GetUID()), "fetch"), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "fetch", fetch.Spec.Template.Spec.InitContainers[0].Resources, larger)
}
