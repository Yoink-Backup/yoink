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
