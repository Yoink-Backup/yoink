package repository_test

import (
	"math"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// The logical size is what the point captured: the payload's plaintext and the data the payload only names.
func TestAPointsLogicalBytesAreItsPayloadAndTheDataItNames(t *testing.T) {
	m := &repository.Manifest{Payload: repository.Payload{Size: 4096}, Checks: map[string]string{"chunkBytes": "2000000000", "storedBytes": "7"}}
	if got := m.LogicalBytes(); got != 2000004096 {
		t.Fatal(got)
	}
	plain := &repository.Manifest{Payload: repository.Payload{Size: 123}, Checks: map[string]string{"chunkBytes": "-4"}}
	if got := plain.LogicalBytes(); got != 123 {
		t.Fatal(got)
	}
}

func TestLogicalByteChecksUseTheFullCounterRange(t *testing.T) {
	for _, tc := range []struct {
		check   string
		payload int64
		want    int64
	}{
		{"9000000000000000000", 1, 9000000000000000001},
		{"9223372036854775807", 1, math.MaxInt64},
		{"10", math.MaxInt64 - 1, math.MaxInt64},
		{"9223372036854775808", 1, 1},
		{"+10", 1, 1},
		{"00010", 1, 11},
	} {
		m := repository.Manifest{Payload: repository.Payload{Size: tc.payload}, Checks: map[string]string{"chunkBytes": tc.check}}
		if got := m.LogicalBytes(); got != tc.want {
			t.Errorf("payload %d, check %q: got %d, want %d", tc.payload, tc.check, got, tc.want)
		}
	}
}
