package enrollment

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

// The roles whose code runs the Controller's methods, which each test names for the method it calls: the enrollment
// runner reconciles, the restore reviewer and the coordinator resolve a Restore's source, the reviewer an into's
// target, the coordinator freezes a capture's catalog and checks its inputs, and it previews the enrollment's
// coverage.
var (
	runnerAPI   = recorded.For("", "yoink-enrollment")
	resolverAPI = recorded.For("", "yoink-restore-admission", "yoink-coordinator")
	targetAPI   = recorded.For("", "yoink-restore-admission")
	captureAPI  = recorded.For("", "yoink-coordinator")
	coverageAPI = recorded.For("", "yoink-coordinator")
)

// as is the Controller with its clients recorded for the roles of r.
func as(c Controller, r *recorded.Recorder) Controller {
	if c.Platform != nil {
		c.Platform = r.Dynamic(c.Platform)
	}
	if c.Metadata != nil {
		c.Metadata = r.Metadata(c.Metadata)
	}
	return c
}

// TestMain fails the package on a request a method makes that its roles' declarations
// (internal/permissions/declared) lack. The tests' subject kinds stand for a deployment's.
func TestMain(m *testing.M) {
	recorded.Main(m, "test.example", "platform.example", "example.org")
}
