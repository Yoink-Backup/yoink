package serve

import (
	"testing"

	core "k8s.io/api/core/v1"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
)

// --transfer-memory raises the transfer workers' memory limit and leaves every other bound as it was; none leaves
// them all, and a limit below their request, or no quantity, is refused.
func TestTransferMemorySetsTheTransferWorkersMemoryLimit(t *testing.T) {
	none, err := TransferResources("", "")
	if err != nil || !none.Limits.Memory().Equal(*coordinator.TransferResources.Limits.Memory()) {
		t.Fatalf("no flag: %v %v", none, err)
	}
	set, err := TransferResources("3Gi", "")
	if _, cpuLimit := set.Limits[core.ResourceCPU]; err != nil || set.Limits.Memory().String() != "3Gi" ||
		!set.Requests.Memory().Equal(*coordinator.TransferResources.Requests.Memory()) ||
		cpuLimit || !set.Requests.Cpu().Equal(*coordinator.TransferResources.Requests.Cpu()) {
		t.Fatalf("3Gi: %v %v", set, err)
	}
	if coordinator.TransferResources.Limits.Memory().String() != "512Mi" {
		t.Fatal("the flag changed the package's default")
	}
	for _, bad := range []string{"64Mi", "lots"} {
		if _, err := TransferResources(bad, ""); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

// --transfer-cpu gives the transfer workers a CPU limit, for a namespace whose ResourceQuota bounds limits.cpu, and
// leaves every other bound as it was; a limit below their request, or no quantity, is refused.
func TestTransferCPUGivesTheTransferWorkersACPULimit(t *testing.T) {
	set, err := TransferResources("", "4")
	if err != nil || set.Limits.Cpu().String() != "4" ||
		!set.Requests.Cpu().Equal(*coordinator.TransferResources.Requests.Cpu()) ||
		!set.Limits.Memory().Equal(*coordinator.TransferResources.Limits.Memory()) || !set.Requests.Memory().Equal(*coordinator.TransferResources.Requests.Memory()) {
		t.Fatalf("4: %v %v", set, err)
	}
	if _, limited := coordinator.TransferResources.Limits[core.ResourceCPU]; limited {
		t.Fatal("the flag changed the package's default")
	}
	for _, bad := range []string{"50m", "lots"} {
		if _, err := TransferResources("", bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

// A restore stream's server spends about 8 to 10 ms of CPU on each MB it serves (its reads' TLS, the chunks'
// decryption, decompression and SHA-256 checks, and the stream's own SHA-256), so a CPU limit holds a restore to about
// 100 MB/s for each CPU whatever its store and its step could do: half a CPU served about 50 MB/s, throttled in nearly
// every period. Without --transfer-cpu the transfer workers have no CPU limit and use the CPU their node has free.
func TestTheTransferWorkersHaveNoCPULimitByDefault(t *testing.T) {
	none, err := TransferResources("", "")
	if err != nil {
		t.Fatal(err)
	}
	if limit, limited := none.Limits[core.ResourceCPU]; limited {
		t.Fatalf("the transfer workers' CPU is limited to %s by default", limit.String())
	}
	if none.Requests.Cpu().IsZero() {
		t.Fatal("the transfer workers request no CPU")
	}
}
