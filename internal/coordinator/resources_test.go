package coordinator

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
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
	check, err := (&Runner{PlatformImage: platform, Isolation: testIsolation()}).isolationContainer(t.Context())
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

// A seal of a point with object sets and a materialize move many objects at once, each holding a part and its sealed
// copy and encrypting or decrypting them: they get ObjectWorkerResources of their workers, room for the workers' memory
// and CPU for the cipher. A seal without object sets streams one archive and keeps TransferResources.
func TestTheJobsThatMoveObjectSetsGetRoomForTheirWorkers(t *testing.T) {
	owner := metav1.OwnerReference{APIVersion: "backup.yoink-backup.org/v1alpha2", Kind: "Backup", Name: "orders-run", UID: "backup-uid"}
	platform := "registry.example/yoink@sha256:" + strings.Repeat("c", 64)
	seal := SealJob{
		Namespace: "shop", Name: "orders-run-seal", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Backup: "orders-run", Tier: "t2", Interval: 24 * time.Hour, SealConfigMap: "orders-run-seal",
		RunVolumeClaim: "orders-run", Deadline: time.Hour,
	}
	plain, err := seal.Build()
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "seal without object sets", plain.Spec.Template.Spec.Containers[0].Resources, TransferResources)
	seal.ObjectSets = []sealObjectSet{{SealObjectSet: SealObjectSet{Artifact: "blobs", Inventory: "blobs.json"}}}
	sets, err := seal.Build()
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "seal with object sets", sets.Spec.Template.Spec.Containers[0].Resources, SealResourcesFor(worker.DefaultObjectWorkers))
	if args := strings.Join(sets.Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, fmt.Sprintf("--object-workers %d", worker.DefaultObjectWorkers)) {
		t.Fatalf("the seal moves the default workers' objects at once: %s", args)
	}
	// an object set's procedure names its workers: the seal moves the most any set names, with resources to match
	seal.ObjectSets = append(seal.ObjectSets, sealObjectSet{SealObjectSet: SealObjectSet{Artifact: "snapshots", Inventory: "snapshots.json"}, workers: 16})
	wide, err := seal.Build()
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "seal of 16 workers", wide.Spec.Template.Spec.Containers[0].Resources, SealResourcesFor(16))
	if args := strings.Join(wide.Spec.Template.Spec.Containers[0].Args, " "); !strings.Contains(args, "--object-workers 16") {
		t.Fatalf("the seal moves 16 objects at once: %s", args)
	}
	materialize, err := MaterializeJob{
		Namespace: "shop", Name: "orders-drill-r1", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Point: "sha256:" + strings.Repeat("e", 64), Artifact: "blobs", Inventory: "/point/blobs.json", TargetSecret: "orders-drill-bucket",
		RunVolumeClaim: "orders-drill", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "materialize", materialize.Spec.Template.Spec.Containers[0].Resources, MaterializeResources)
	if got := SealResourcesFor(worker.DefaultObjectWorkers).Limits[core.ResourceMemory]; got.Cmp(TransferResources.Limits[core.ResourceMemory]) <= 0 {
		t.Fatal("the object workers need more memory than one streamed archive")
	}
	// each of the materialize's workers holds a part and its sealed copy
	perWorker := resource.NewQuantity(int64(MaterializeObjectWorkers)*2*repository.PartSize, resource.BinarySI)
	if got := MaterializeResources.Limits[core.ResourceMemory]; got.Cmp(*perWorker) <= 0 {
		t.Fatalf("the materialize's %d workers need more than %s", MaterializeObjectWorkers, perWorker)
	}
}

// A recovery service's server and further containers add the capabilities their runtimes name, each its own, and
// stay in the restricted context otherwise.
func TestAServiceContainerAddsItsRuntimesCapabilities(t *testing.T) {
	var svc ServiceSpec
	svc.Port, svc.DataPath = 6443, "/var/lib/etcd"
	svc.Readiness.Exec = []string{"kube-apiserver", "--version"}
	svc.Containers = []ServiceContainer{{Name: "etcd", Args: []string{"etcd"}}}
	check, err := (&Runner{PlatformImage: "registry.example/yoink@sha256:" + strings.Repeat("c", 64), Isolation: testIsolation()}).isolationContainer(t.Context())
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
