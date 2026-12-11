package coordinator

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// mirroredRuntime is a cluster's live runtime of kind, namespace and name with the image digest, which it pulls from
// its own registry.
func mirroredRuntime(kind, ns, name, digest, registry string) *unstructured.Unstructured {
	return object(g, kind, ns, name, map[string]any{"image": map[string]any{
		"digest": digest, "platform": "linux/amd64", "sources": []any{map[string]any{"registry": registry}},
	}})
}

// A point restored in another cluster runs the image its catalog froze, pulled from where that cluster's runtime of the
// same name pulls the same image: the sources say where a cluster pulls an image from, its digest what runs, and the
// cluster that froze the point may keep its registry private.
func TestARestoreStepPullsTheFrozenImageFromTheLiveRuntimesSources(t *testing.T) {
	for _, tc := range []struct {
		name string
		live *unstructured.Unstructured
		want string
	}{
		{"same digest", mirroredRuntime("ClusterBackupRuntime", "", "postgres-client", frozenClient, "mirror.example/pg"), "mirror.example/pg@" + frozenClient},
		{"other digest", mirroredRuntime("ClusterBackupRuntime", "", "postgres-client", fixedClient, "mirror.example/pg"), "registry.example/pg@" + frozenClient},
		{"other name", mirroredRuntime("ClusterBackupRuntime", "", "other-tools", frozenClient, "mirror.example/pg"), "registry.example/pg@" + frozenClient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, step := restoreStepImage(t, tc.live)
			if image != tc.want || step.Runtime != nil {
				t.Fatalf("image %s runtime %+v, want %s and no replacement", image, step.Runtime, tc.want)
			}
		})
	}
}

// A recovery service frozen with a point pulls its frozen image from the sources of the cluster's runtime of the same
// name that names the same image, and from the frozen ones otherwise.
func TestARecoveryServicePullsTheFrozenImageFromTheLiveRuntimesSources(t *testing.T) {
	server := "sha256:" + strings.Repeat("8", 64)
	for _, tc := range []struct {
		name string
		live *unstructured.Unstructured
		want string
	}{
		{"same digest", mirroredRuntime("BackupRuntime", "shop", "server", server, "mirror.example/server"), "mirror.example/server@" + server},
		{"other digest", mirroredRuntime("BackupRuntime", "shop", "server", "sha256:"+strings.Repeat("9", 64), "mirror.example/server"), "registry.example/server@" + server},
		{"none", nil, "registry.example/server@" + server},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, restore, cat := restoreEnv(t)
			if tc.live != nil {
				if _, err := e.platform.Resource(NamespacedRuntimes).Namespace("shop").Create(t.Context(), tc.live, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			d := serviceDrill{t: t, e: e, restore: restore, cat: withTarget(t, cat, storeService())}
			d.fetched()
			pod, err := e.kube.CoreV1().Pods("shop").Get(t.Context(), shortName(string(restore.GetUID()), "target-store"), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if c := pod.Spec.Containers[0]; c.Image != tc.want {
				t.Fatalf("image %s, want %s", c.Image, tc.want)
			}
		})
	}
}
