package api_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

func TestSizesRoundBeforeTheyChooseTheirUnit(t *testing.T) {
	for n, want := range map[int64]string{999: "999 bytes", 9960: "10 kB", 993280: "993 kB", 999950: "1.0 MB", 1234567: "1.2 MB", 5242880: "5.2 MB"} {
		if got := api.ByteSize(n); got != want {
			t.Errorf("%d: got %q, want %q", n, got, want)
		}
	}
}
