package main

import (
	"embed"
	"io/fs"

	"github.com/Yoink-Backup/yoink/internal/serve"
)

// crdFiles are the CRDs generated from internal/api/v1alpha2, which the chart ships: the coordinator compares the
// cluster's with them at start (internal/crdcheck).
//
//go:embed deploy/charts/yoink/files/crds/*.yaml
var crdFiles embed.FS

func init() {
	crds, err := fs.Sub(crdFiles, "deploy/charts/yoink/files/crds")
	if err != nil {
		panic(err)
	}
	serve.CRDs = crds
}
