// Package deploy holds what deploys yoink: the Helm chart (charts/yoink) and, for the program, the CRDs generated from
// internal/api/v1alpha2, which the chart ships and the binary embeds. go:embed reaches only files below the package's
// directory, so the embed lives here, next to the chart.
package deploy

import (
	"embed"
	"io/fs"
)

//go:embed charts/yoink/files/crds/*.yaml
var crdFiles embed.FS

// CRDs are the build's generated CustomResourceDefinitions (charts/yoink/files/crds), one YAML file each, which the
// coordinator compares the cluster's with at start (internal/crdcheck) and `yoink crds` prints.
var CRDs = func() fs.FS {
	crds, err := fs.Sub(crdFiles, "charts/yoink/files/crds")
	if err != nil {
		panic(err)
	}
	return crds
}()
