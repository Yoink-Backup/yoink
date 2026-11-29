package serve

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

// claimAPI records a step's claim (procedure-claim) for the step account, which holds yoink-step-claim-pods in its
// own namespace (the tests' execution) and yoink-step-claim-tickets in the journal.
var claimAPI = recorded.Account(map[string]string{"yoink-step-claim-pods": "execution", "yoink-step-claim-tickets": "journal"})

// TestMain fails the package on a recorded request the roles' declarations (internal/permissions/declared) lack.
func TestMain(m *testing.M) {
	recorded.Main(m)
}
