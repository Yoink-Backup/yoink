package coordinator

import (
	"slices"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A namespace whose ResourceQuota bounds limits.cpu and limits.memory (as a hosting's application namespaces often have) admits a Pod only
// when each of its containers declares both limits and both requests: the API server refuses the Pod otherwise ("failed
// quota: must specify limits.cpu"), and a step, a seal, a fetch or a target never starts. So every container the
// coordinator starts in a DataSet's namespace is bounded in CPU and memory.
func TestEveryContainerTheCoordinatorStartsDeclaresItsLimitsAndRequests(t *testing.T) {
	owner := metav1.OwnerReference{APIVersion: "backup.yoink-backup.org/v1alpha2", Kind: "Backup", Name: "orders-run", UID: "backup-uid"}
	platform := "registry.example/yoink@sha256:" + strings.Repeat("c", 64)
	step := stepJob()
	step.Steps[0].Resources = DefaultStepResources
	stepBuilt, err := step.Build()
	if err != nil {
		t.Fatal(err)
	}
	seal, err := SealJob{
		Namespace: "shop", Name: "orders-run-seal", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Backup: "orders-run", Tier: "t2", Interval: 24 * time.Hour, SealConfigMap: "orders-run-seal",
		RunVolumeClaim: "orders-run", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	fetch, err := FetchJob{
		Namespace: "shop", Name: "orders-drill-fetch", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Point: "sha256:" + strings.Repeat("e", 64), RunVolumeClaim: "orders-drill", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	var svc ServiceSpec
	svc.Port, svc.DataPath, svc.WritablePaths = 5432, "/var/lib/postgresql/data", []string{"/tmp"}
	svc.Readiness.Exec = []string{"pg_isready"}
	check, err := (&Runner{Isolation: testIsolation()}).isolationContainer(t.Context(), platform)
	if err != nil {
		t.Fatal(err)
	}
	target, err := servicePod(svc, "orders-drill-target", "shop", serviceRunner{Image: "registry.example/pg@" + runtimeDigest}, nil, check, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pods := map[string]core.PodSpec{
		"step": stepBuilt.Spec.Template.Spec, "seal": seal.Spec.Template.Spec, "fetch": fetch.Spec.Template.Spec, "target": target.Spec,
	}
	for kind, pod := range pods {
		for _, c := range append(append([]core.Container{}, pod.InitContainers...), pod.Containers...) {
			for _, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
				if _, ok := c.Resources.Limits[name]; !ok {
					t.Errorf("%s container %s declares no %s limit", kind, c.Name, name)
				}
				if _, ok := c.Resources.Requests[name]; !ok {
					t.Errorf("%s container %s declares no %s request", kind, c.Name, name)
				}
			}
		}
	}
}

// A recovery service's server and further containers add the capabilities their runtimes name, each its own, and
// stay in the restricted context otherwise.
func TestAServiceContainerAddsItsRuntimesCapabilities(t *testing.T) {
	var svc ServiceSpec
	svc.Port, svc.DataPath = 6443, "/var/lib/etcd"
	svc.Readiness.Exec = []string{"kube-apiserver", "--version"}
	svc.Containers = []ServiceContainer{{Name: "etcd", Args: []string{"etcd"}}}
	check, err := (&Runner{Isolation: testIsolation()}).isolationContainer(t.Context(), "registry.example/yoink@sha256:"+strings.Repeat("c", 64))
	if err != nil {
		t.Fatal(err)
	}
	server := serviceRunner{Image: "registry.example/api@" + runtimeDigest, Capabilities: []string{"NET_BIND_SERVICE"}}
	etcd := serviceRunner{Image: "registry.example/etcd@" + runtimeDigest}
	pod, err := servicePod(svc, "target", "shop", server, []serviceRunner{etcd}, check, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	api, further := pod.Spec.Containers[0], pod.Spec.Containers[1]
	if !slices.Equal(api.SecurityContext.Capabilities.Add, []core.Capability{"NET_BIND_SERVICE"}) || len(further.SecurityContext.Capabilities.Add) != 0 ||
		!slices.Equal(api.SecurityContext.Capabilities.Drop, []core.Capability{"ALL"}) || *api.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("server %+v, further %+v", api.SecurityContext, further.SecurityContext)
	}
}
