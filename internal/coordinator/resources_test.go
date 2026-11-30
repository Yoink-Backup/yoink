package coordinator

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"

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
	target, err := servicePod(svc, "orders-drill-target", "shop", "registry.example/pg@"+runtimeDigest, check, nil, nil, nil)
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

// A seal of a point with object sets and a materialize move many objects at once (worker.DefaultObjectWorkers), each
// holding a part and its sealed copy and encrypting or decrypting them: they get ObjectSetTransferResources, room for
// the workers' memory and CPU for the cipher. A seal without object sets streams one archive and keeps TransferResources.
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
	sameBounds(t, "seal with object sets", sets.Spec.Template.Spec.Containers[0].Resources, ObjectSetTransferResources)
	materialize, err := MaterializeJob{
		Namespace: "shop", Name: "orders-drill-r1", Owner: owner, PlatformImage: platform, Broker: "http://broker:8080",
		DataSet: "orders", Point: "sha256:" + strings.Repeat("e", 64), Artifact: "blobs", Inventory: "/point/blobs.json", TargetSecret: "orders-drill-bucket",
		RunVolumeClaim: "orders-drill", Deadline: time.Hour,
	}.Build()
	if err != nil {
		t.Fatal(err)
	}
	sameBounds(t, "materialize", materialize.Spec.Template.Spec.Containers[0].Resources, MaterializeResources)
	if got := ObjectSetTransferResources.Limits[core.ResourceMemory]; got.Cmp(TransferResources.Limits[core.ResourceMemory]) <= 0 {
		t.Fatal("the object workers need more memory than one streamed archive")
	}
	// each of the materialize's workers holds a part and its sealed copy
	perWorker := resource.NewQuantity(int64(MaterializeObjectWorkers)*2*repository.PartSize, resource.BinarySI)
	if got := MaterializeResources.Limits[core.ResourceMemory]; got.Cmp(*perWorker) <= 0 {
		t.Fatalf("the materialize's %d workers need more than %s", MaterializeObjectWorkers, perWorker)
	}
}

// A materialize Job that names no workers moves 16 objects at once: on a set of 4943 objects (136 GB) 8 workers read
// 100 MB/s, 16 read 150 MB/s and 32 no more. CPU follows the bytes read rather than the workers (1.1, 1.2 and 1.2
// CPUs), memory the workers (350, 871 and 1671 MiB); the requests cover what the Job uses, the limits leave headroom.
func TestAMaterializeJobsDefaultWorkersAndBounds(t *testing.T) {
	if MaterializeObjectWorkers != 16 {
		t.Fatalf("default workers %d, want 16", MaterializeObjectWorkers)
	}
	for _, c := range []struct {
		workers               int
		reqCPU, reqMem        string
		limitCPU, limitMemory string
	}{
		{8, "1400m", "1Gi", "2800m", "2Gi"},
		{16, "1800m", "1536Mi", "3600m", "3Gi"},
		{32, "2600m", "2560Mi", "5200m", "5Gi"},
	} {
		want := core.ResourceRequirements{
			Requests: core.ResourceList{core.ResourceCPU: resource.MustParse(c.reqCPU), core.ResourceMemory: resource.MustParse(c.reqMem)},
			Limits:   core.ResourceList{core.ResourceCPU: resource.MustParse(c.limitCPU), core.ResourceMemory: resource.MustParse(c.limitMemory)},
		}
		sameBounds(t, fmt.Sprintf("%d workers", c.workers), MaterializeResourcesFor(c.workers), want)
	}
}
