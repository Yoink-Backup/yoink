package switchover

import (
	"context"
	"slices"
	"strings"
	"testing"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const inClusterSteps = `
    verify:
      steps:
        - {name: smoke, type: action, actionRef: touch, where: target, namespace: checks, with: {what: smoke}, bind: {api: targetApi}}
`

// A step in the target cluster runs as a Pod there, signed in with the target's binding: the runtime's image from its
// registry, its files from a ConfigMap and its bindings from a Secret of the run, the platform's security context; the
// run removes all three when the Pod ended, and a failed Pod fails the step.
func TestAStepInAClusterRunsAsAPodThere(t *testing.T) {
	plan := strings.Replace(enginePlan, "    verify:\n      steps:\n        - {name: fourth, type: action, actionRef: touch, with: {what: fourth}, bind: {api: targetApi}}\n", inClusterSteps, 1)
	b := engineBundle(t, plan)
	for _, outcome := range []core.PodPhase{core.PodSucceeded, core.PodFailed} {
		client := fake.NewClientset()
		var created *core.Pod
		client.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			created = a.(k8stesting.CreateAction).GetObject().(*core.Pod).DeepCopy()
			created.Status.Phase = outcome
			return false, nil, nil
		})
		client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, created, nil
		})
		var server string
		e := open(t, b, t.TempDir(), &fakeEngine{}, &person{}, func(o *Options) {
			o.Clusters = func(keys map[string]string) (kubernetes.Interface, error) {
				server = keys["server"]
				return client, nil
			}
			o.PollInterval = 1
		})
		err := e.Run(context.Background())
		if outcome == core.PodFailed {
			if err == nil || !strings.Contains(err.Error(), "failed in the target cluster") {
				t.Fatalf("a failed Pod: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if server != "https://target.example.com" || created == nil || created.Namespace != "checks" {
			t.Fatalf("the Pod %+v in the cluster of %s", created, server)
		}
		c := created.Spec.Containers[0]
		if c.Image != "docker.io/library/busybox@sha256:0000000000000000000000000000000000000000000000000000000000000002" ||
			!slices.Equal(append(c.Command, c.Args...), []string{"/act", "smoke"}) || !*c.SecurityContext.ReadOnlyRootFilesystem {
			t.Fatalf("container %+v", c)
		}
		mounts := map[string]bool{}
		for _, m := range c.VolumeMounts {
			mounts[m.MountPath] = true
		}
		if !mounts["/work"] || !mounts["/tmp"] || !mounts["/procedure"] || !mounts["/bindings"] {
			t.Fatalf("mounts %v", mounts)
		}
		// the run's ConfigMap, Secret and Pod are gone
		if pods, _ := client.CoreV1().Pods("checks").List(context.Background(), metav1ListOptions()); len(pods.Items) != 0 {
			t.Fatalf("pods left: %d", len(pods.Items))
		}
		if secrets, _ := client.CoreV1().Secrets("checks").List(context.Background(), metav1ListOptions()); len(secrets.Items) != 0 {
			t.Fatal("the bindings' Secret is left")
		}
	}
}

func metav1ListOptions() metav1.ListOptions { return metav1.ListOptions{} }
