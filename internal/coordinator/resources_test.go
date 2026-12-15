package coordinator

import (
	"slices"
	"strings"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Every container the coordinator starts in a DataSet's namespace requests CPU and memory, so the scheduler places it
// where both are free, and limits its memory, as a namespace whose ResourceQuota bounds limits.memory requires. None
// limits its CPU by default: a CPU limit throttles the container even on an idle node (a restore stream's server held
// at half a CPU served about 50 MB/s, throttled in nearly every period), and only a namespace whose quota bounds
// limits.cpu needs one, which a step's declared resources, the coordinator's --transfer-cpu or the namespace's
// LimitRange gives.
func TestEveryContainerTheCoordinatorStartsRequestsCPUAndMemoryAndLimitsOnlyMemory(t *testing.T) {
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
				if q, ok := c.Resources.Requests[name]; !ok || q.Sign() <= 0 {
					t.Errorf("%s container %s requests no %s", kind, c.Name, name)
				}
			}
			if _, ok := c.Resources.Limits[core.ResourceMemory]; !ok {
				t.Errorf("%s container %s declares no memory limit", kind, c.Name)
			}
			if q, ok := c.Resources.Limits[core.ResourceCPU]; ok {
				t.Errorf("%s container %s limits its CPU to %s", kind, c.Name, q.String())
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
