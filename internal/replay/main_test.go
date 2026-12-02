package replay_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/kubeapi/kubeapitest"
)

// TestMain lets the test binary stand in for a kubeconfig's exec credential plugin.
func TestMain(m *testing.M) { kubeapitest.Main(m) }
