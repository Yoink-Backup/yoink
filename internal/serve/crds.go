package serve

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/crdcheck"
	"github.com/Yoink-Backup/yoink/internal/metrics"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
)

// CRDs are the build's generated CustomResourceDefinitions (deploy/charts/yoink/files/crds), one YAML file each, which
// main embeds.
var CRDs fs.FS

// checkCRDs compares the CRDs the cluster serves with the build's. A CRD or served version the build needs that the
// cluster lacks is an error: the coordinator cannot work and says how to fix it. A schema that differs, which is normal
// while a rollout changes the CRDs and the program at different moments, is a warning in the log, a Warning Event on
// the CRD and 1 in differs per CRD and version; the coordinator goes on.
func checkCRDs(ctx context.Context, client dynamic.Interface, crds fs.FS, events record.EventRecorder, differs *metrics.Family, log *slog.Logger) error {
	r, err := crdcheck.Check(ctx, client, crds)
	if err != nil {
		return fmt.Errorf("the cluster's CRDs: %w", err)
	}
	if len(r.Missing) > 0 {
		return fmt.Errorf("the cluster does not serve what this build needs: %s; apply this build's CRDs (the chart's crds, "+
			"or the build's crds.yaml) before the program", strings.Join(r.Missing, ", "))
	}
	for _, d := range r.Differing {
		log.Warn("a CRD's schema differs from this build's: the CRDs and the program are of different builds",
			"crd", d.CRD, "version", d.Version)
		crd := &unstructured.Unstructured{}
		crd.SetAPIVersion("apiextensions.k8s.io/v1")
		crd.SetKind("CustomResourceDefinition")
		crd.SetName(d.CRD)
		events.Eventf(crd, corev1.EventTypeWarning, "CRDSchemaDiffers",
			"the schema of %s %s differs from the coordinator's build: apply the CRDs of the build that runs", d.CRD, d.Version)
		differs.Set(map[string]string{"crd": d.CRD, "version": d.Version}, 1)
	}
	return nil
}
