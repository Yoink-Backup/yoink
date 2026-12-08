package coordinator

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

const testJournal = "yoink-journal"

// coordinatorAPI records what every test's coordinator (its Runner and Scheduler, never the test's own fixtures and
// checks) asks the API server for; TestMain holds it to the coordinator's declaration, whose namespace rules hold in
// its journal.
var coordinatorAPI = recorded.Account(map[string]string{"yoink-coordinator": testJournal, "yoink-coordinator-api-tokens": testJournal})

// TestMain fails the package on a request the coordinator makes that its declaration
// (internal/permissions/declared/yoink-coordinator.yaml) lacks, so a role that grants the declaration cannot miss a
// verb the code uses. The tests' subject and input kinds stand for a deployment's subject kinds.
func TestMain(m *testing.M) {
	recorded.Main(m, "platform.example", "stores.example.com", "example.com")
}
