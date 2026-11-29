package archiveserver

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

// serverAPI records the server's own requests (its DataSet lookup); the API server library's delegated
// authentication and authorization are declared by hand (internal/permissions/declared/yoink-api.yaml).
var serverAPI = recorded.For("", "yoink-api")

// TestMain fails the package on a recorded request yoink-api's declaration lacks.
func TestMain(m *testing.M) {
	recorded.Main(m)
}
