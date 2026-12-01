package coordinator

import (
	"fmt"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A DataSet's status shows the newest finished restores and always the newest restore test and the newest restore a
// person asked for, so many of the one kind never push the other's last outcome out.
func TestTheStatusKeepsTheNewestRestoreTestAndTheNewestRestoreOfAPerson(t *testing.T) {
	var records []RestoreRecord
	records = append(records, RestoreRecord{Restore: "test-old", Mode: api.ModeDrill}, RestoreRecord{Restore: "test-newest", Mode: api.ModeDrill},
		RestoreRecord{Restore: "copy-old", Mode: api.ModeBeside})
	for i := range shownRestores + 2 {
		records = append(records, RestoreRecord{Restore: fmt.Sprintf("copy-%d", i), Mode: api.ModeBeside})
	}
	shown := shownRecords(records)
	if len(shown) != shownRestores+1 || shown[0].Restore != "test-newest" || shown[1].Restore != "copy-2" || shown[len(shown)-1].Restore != fmt.Sprintf("copy-%d", shownRestores+1) {
		t.Fatalf("shown: %+v", shown)
	}
	// the other way round: restore tests only among the newest, and one restore of a person before them
	records = []RestoreRecord{{Restore: "into", Mode: api.ModeInto}}
	for i := range shownRestores {
		records = append(records, RestoreRecord{Restore: fmt.Sprintf("test-%d", i), Mode: api.ModeDrill})
	}
	if shown := shownRecords(records); len(shown) != shownRestores+1 || shown[0].Restore != "into" {
		t.Fatalf("shown: %+v", shown)
	}
	if shown := shownRecords(records[1:4]); len(shown) != 3 {
		t.Fatalf("shown: %+v", shown)
	}
}
