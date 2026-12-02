package switchover

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/deploy"
	"github.com/Yoink-Backup/yoink/internal/crdcompat"
	"github.com/Yoink-Backup/yoink/internal/kubeapi"
)

// VersionAnnotation is the annotation of the platform's CRDs that names the Yoink! release whose chart applied them.
const VersionAnnotation = "backup.yoink-backup.org/version"

// SwitchoverCRDs are the platform's CRDs whose objects a switchover writes in a cluster: the source's Backups, the
// target's import and Restores, the DataSets they name and the run's record.
var SwitchoverCRDs = []string{
	"backups.backup.yoink-backup.org", "clusterbackupimports.backup.yoink-backup.org", "datasets.backup.yoink-backup.org",
	"restores.backup.yoink-backup.org", "switchovers.backup.yoink-backup.org",
}

var crdResource = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

// Compatible tells whether a cluster's platform takes what this program writes: each of SwitchoverCRDs as the cluster
// serves it must take every object of this program's schema (own, the CRDs it was built with), with no field this
// program knows removed, no value it takes refused and no field newly required (crdcompat), apart from the status,
// which a switchover never writes. An incompatible cluster is an error naming its release (VersionAnnotation) and
// this program's, version. A cluster that serves none of them has no platform yet, as a target before its
// provision: false and no error, unless need says a step needs the platform there now.
func Compatible(ctx context.Context, client dynamic.Interface, own fs.FS, version string, need bool) (bool, error) {
	ours, theirs := map[string][]byte{}, map[string][]byte{}
	release := ""
	var missing []string
	for _, name := range SwitchoverCRDs {
		// controller-gen names a CRD's file <group>_<plural>.yaml
		plural, group, _ := strings.Cut(name, ".")
		raw, err := fs.ReadFile(own, group+"_"+plural+".yaml")
		if err != nil {
			return false, fmt.Errorf("this program carries no CRD %s: %w", name, err)
		}
		ours[name] = raw
		live, err := client.Resource(crdResource).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, name)
			continue
		}
		if err != nil {
			return false, fmt.Errorf("the cluster's CRD %s: %w", name, err)
		}
		if v := live.GetAnnotations()[VersionAnnotation]; v != "" && release == "" {
			release = v
		}
		if theirs[name], err = json.Marshal(live.Object); err != nil {
			return false, err
		}
	}
	if len(missing) == len(SwitchoverCRDs) && !need {
		return false, nil
	}
	theirRelease := "Yoink! " + release
	if release == "" {
		theirRelease = "Yoink! of an unknown release (its CRDs name none in " + VersionAnnotation + ")"
	}
	if len(missing) > 0 {
		return false, fmt.Errorf("the cluster serves no %s, which a switchover writes: install Yoink! there first (the cluster runs %s, this yoink is %s)",
			strings.Join(missing, ", "), theirRelease, version)
	}
	breaking, err := crdcompat.Breaking(ours, theirs, nil)
	if err != nil {
		return false, err
	}
	var differs []string
	for _, b := range breaking {
		// <crd> <version> <path>: what; a switchover writes no status
		if fields := strings.Fields(b); len(fields) > 2 && (fields[2] == ".status" || strings.HasPrefix(fields[2], ".status.")) {
			continue
		}
		differs = append(differs, b)
	}
	if len(differs) > 0 {
		return false, fmt.Errorf("the cluster runs %s, whose CRDs do not take what this yoink %s writes: %s; run the switchover with the yoink of the cluster's release, or update the cluster's Yoink! first",
			theirRelease, version, strings.Join(differs, "; "))
	}
	return true, nil
}

// KubernetesCompat checks a cluster's platform through its API server against the CRDs this program carries.
type KubernetesCompat struct {
	// Version is this program's release, which a refusal names.
	Version string
}

// Check implements CompatChecker.
func (k KubernetesCompat) Check(ctx context.Context, keys map[string]string, need bool) (bool, error) {
	cfg, err := kubeapi.RESTConfig(keys)
	if err != nil {
		return false, err
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return false, err
	}
	return Compatible(ctx, client, deploy.CRDs, k.Version, need)
}
