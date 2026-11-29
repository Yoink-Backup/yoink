// Command yoink-api is the backup platform's archive API server (internal/archive/archiveserver): an aggregated Kubernetes API that
// serves the platform's kept step logs and its recovery points, built apart from the public yoink program so that program carries none of
// the API server's code.
package main

import (
	"fmt"
	"os"

	genericapiserver "k8s.io/apiserver/pkg/server"

	"github.com/Yoink-Backup/yoink/internal/archive/archiveserver"
	"github.com/Yoink-Backup/yoink/internal/memlimit"
	"github.com/Yoink-Backup/yoink/internal/permissions"
)

// version is the release's, set by the image's build (-X main.version).
var version = "0.0.0-dev"

func main() {
	// the garbage collector keeps the heap below the container's memory limit (internal/memlimit)
	if limit, err := memlimit.Apply(); err != nil {
		fmt.Fprintln(os.Stderr, "yoink-api: warning: no soft memory limit:", err)
	} else if limit > 0 {
		fmt.Fprintf(os.Stderr, "yoink-api: soft memory limit %d MiB, %.0f%% of the container's\n", limit>>20, memlimit.Ratio*100)
	}
	// the same document yoink's `permissions` prints, which the image holds at /permissions.yaml
	if len(os.Args) == 2 && os.Args[1] == "permissions" {
		document, err := permissions.Document(version)
		if err != nil {
			fmt.Fprintln(os.Stderr, "yoink-api:", err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(document)
		return
	}
	if err := archiveserver.Run(genericapiserver.SetupSignalContext(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "yoink-api:", err)
		os.Exit(1)
	}
}
