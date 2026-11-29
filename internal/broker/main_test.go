package broker_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

// The broker's adapters' requests, recorded for its ClusterRole.
var brokerAPI = recorded.For("", "backup-broker")

// TestMain fails the package on a request the broker makes that its declaration
// (internal/permissions/declared/backup-broker.yaml) lacks.
func TestMain(m *testing.M) {
	recorded.Main(m)
}
