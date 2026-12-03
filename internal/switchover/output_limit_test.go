package switchover

import (
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestJournalSummaryStopsReadingAtTheRetentionLimit(t *testing.T) {
	want := strings.Repeat("x", maxOutput-2)
	input := io.MultiReader(strings.NewReader(" "+want+" "), iotest.ErrReader(io.ErrUnexpectedEOF))
	got, err := journalSummary(input)
	if err != nil || got != want {
		t.Fatalf("summary length %d, error %v", len(got), err)
	}
}

func TestEvidenceTailKeepsTheLastBytesAcrossWrites(t *testing.T) {
	var tail evidenceTail
	for _, part := range []string{"old", strings.Repeat("x", maxOutput+1), "last"} {
		if n, err := io.WriteString(&tail, part); err != nil || n != len(part) {
			t.Fatalf("write %d of %d: %v", n, len(part), err)
		}
	}
	if tail.buf.String() != strings.Repeat("x", maxOutput-4)+"last" {
		t.Fatal("incorrect evidence tail")
	}
}
