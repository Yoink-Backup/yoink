package restoreadmission

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

// reviewerAPI records the reviewer's own requests: its resolvers' are recorded where they are tested
// (internal/enrollment).
var reviewerAPI = recorded.For("", "yoink-restore-admission")

// TestMain fails the package on a request the reviewer makes that its declaration
// (internal/permissions/declared/yoink-restore-admission.yaml) lacks.
func TestMain(m *testing.M) {
	recorded.Main(m)
}
