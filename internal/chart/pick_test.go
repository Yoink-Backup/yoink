package chart

import (
	"strings"
	"testing"
)

// The broker is told how long a point surely stays kept, so that a restore test of an older point picks none that may
// expire: the capture site's points store's lock, and no more than its objects store's less the 30 days of the reuse
// window.
func TestTheBrokerKnowsHowLongAPointIsKept(t *testing.T) {
	broker := toJSON(t, named(t, render(t), "Deployment", "backup-broker"))
	if !strings.Contains(broker, `"--backup-lock-days=30"`) {
		t.Fatalf("the broker's arguments: %s", broker)
	}
}
