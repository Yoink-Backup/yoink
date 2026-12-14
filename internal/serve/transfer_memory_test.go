package serve

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/coordinator"
)

// --transfer-memory raises the transfer workers' memory limit and leaves every other bound as it was; none leaves
// them all, and a limit below their request, or no quantity, is refused.
func TestTransferMemorySetsTheTransferWorkersMemoryLimit(t *testing.T) {
	none, err := TransferResources("")
	if err != nil || !none.Limits.Memory().Equal(*coordinator.TransferResources.Limits.Memory()) {
		t.Fatalf("no flag: %v %v", none, err)
	}
	set, err := TransferResources("3Gi")
	if err != nil || set.Limits.Memory().String() != "3Gi" ||
		!set.Requests.Memory().Equal(*coordinator.TransferResources.Requests.Memory()) ||
		!set.Limits.Cpu().Equal(*coordinator.TransferResources.Limits.Cpu()) || !set.Requests.Cpu().Equal(*coordinator.TransferResources.Requests.Cpu()) {
		t.Fatalf("3Gi: %v %v", set, err)
	}
	if coordinator.TransferResources.Limits.Memory().String() != "512Mi" {
		t.Fatal("the flag changed the package's default")
	}
	for _, bad := range []string{"64Mi", "lots"} {
		if _, err := TransferResources(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}
