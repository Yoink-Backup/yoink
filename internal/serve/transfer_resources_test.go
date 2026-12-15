package serve

import (
	"testing"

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
	if err != nil || set.Limits.Memory().String() != "3Gi" ||
		!set.Requests.Memory().Equal(*coordinator.TransferResources.Requests.Memory()) ||
		!set.Limits.Cpu().Equal(*coordinator.TransferResources.Limits.Cpu()) || !set.Requests.Cpu().Equal(*coordinator.TransferResources.Requests.Cpu()) {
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

// --transfer-cpu sets the transfer workers' CPU limit and leaves every other bound as it was; none leaves them all,
// and a limit below their request, or no quantity, is refused.
func TestTransferCPUSetsTheTransferWorkersCPULimit(t *testing.T) {
	before := coordinator.TransferResources.Limits.Cpu().String()
	set, err := TransferResources("", "4")
	if err != nil || set.Limits.Cpu().String() != "4" ||
		!set.Requests.Cpu().Equal(*coordinator.TransferResources.Requests.Cpu()) ||
		!set.Limits.Memory().Equal(*coordinator.TransferResources.Limits.Memory()) || !set.Requests.Memory().Equal(*coordinator.TransferResources.Requests.Memory()) {
		t.Fatalf("4: %v %v", set, err)
	}
	if coordinator.TransferResources.Limits.Cpu().String() != before {
		t.Fatal("the flag changed the package's default")
	}
	for _, bad := range []string{"50m", "lots"} {
		if _, err := TransferResources("", bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

// A restore stream's server spends about 8 to 10 ms of CPU on each MB it serves (its reads' TLS, the chunks'
// decryption, decompression and SHA-256 checks, and the stream's own SHA-256), so a CPU limit of half a CPU held a
// restore to about 50 MB/s whatever its store and its step could do. The transfer workers' default CPU limit lets a
// stream server reach about 100 MB/s.
func TestTheTransferWorkersDefaultCPULimitServesAFastStream(t *testing.T) {
	if limit := coordinator.TransferResources.Limits.Cpu(); limit.MilliValue() < 1000 {
		t.Fatalf("the transfer workers' default CPU limit %s holds a restore stream below 100 MB/s", limit)
	}
}
