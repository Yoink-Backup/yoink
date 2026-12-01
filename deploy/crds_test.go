package deploy

import (
	"io/fs"
	"testing"
)

// The binary carries every generated CRD, which the coordinator checks the cluster's against.
func TestTheBinaryCarriesTheGeneratedCRDs(t *testing.T) {
	files, err := fs.Glob(CRDs, "*.yaml")
	if err != nil || len(files) < 19 {
		t.Fatalf("%d CRDs embedded: %v", len(files), err)
	}
}
