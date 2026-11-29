package procedure

import (
	"encoding/json"
	"errors"
	"runtime"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
)

type imageSpec struct {
	Image struct {
		Digest   string `json:"digest"`
		Platform string `json:"platform"`
	} `json:"image"`
}
type targetSpec struct {
	Isolation string `json:"isolation"`
	Storage   struct {
		Encryption string `json:"encryption"`
		Lifetime   string `json:"lifetime"`
	} `json:"storage"`
	Bindings map[string]struct {
		From   string `json:"from"`
		Config string `json:"configRef"`
	} `json:"bindings"`
}

func (t targetSpec) hasBinding(name string) bool {
	b := t.Bindings[name]
	return b.From != "" || b.Config != ""
}

// decodeAsset checks the identity of a frozen catalog object. The caller still
// authenticates the snapshot and authorizes the actual credentials and mounts.
func decodeAsset[T any](raw []byte, kind, name, ns string) (T, error) {
	var obj resource[T]
	if err := json.Unmarshal(raw, &obj); err != nil || !api.FrozenAPIVersion(obj.APIVersion) ||
		obj.Kind != kind || name == "" || obj.Metadata.Name != name || obj.Metadata.Namespace != ns ||
		obj.Metadata.UID == "" || obj.Metadata.Generation < 1 {
		var zero T
		return zero, errors.New("missing or mismatched frozen catalog resource")
	}
	return obj.Spec, nil
}

// The OCI importer verifies the digest and any architecture-specific variant.
func matchesPlatform(platform string) bool {
	fields := strings.Split(platform, "/")
	return (len(fields) == 2 || len(fields) == 3 && fields[2] != "") && fields[0] == "linux" && fields[1] == runtime.GOARCH
}

// validateAssets also prevents a v2 asset document being interpreted with legacy semantics.
func (l launch) validateAssets(namespace, procedureKind, profileName string) error {
	switch l.Version {
	case 1:
		if len(l.RuntimeResource) != 0 || len(l.TargetProfile) != 0 {
			return errors.New("frozen catalog assets require launch version 2")
		}
		return nil
	case 2:
	default:
		return errors.New("unsupported procedure launch version")
	}
	runtimeNS := namespace
	if l.Runtime.Kind == "ClusterBackupRuntime" {
		runtimeNS = ""
	}
	rt, err := decodeAsset[imageSpec](l.RuntimeResource, l.Runtime.Kind, l.Runtime.Name, runtimeNS)
	if err != nil {
		return err
	}
	if rt.Image.Digest != l.Runtime.Digest || !digestPattern.MatchString(rt.Image.Digest) || !matchesPlatform(rt.Image.Platform) {
		return errors.New("selected image does not match its frozen runtime declaration")
	}
	targetKind, targetNS := "RecoveryTargetProfile", namespace
	if procedureKind == "ClusterBackupProcedure" {
		targetKind, targetNS = "ClusterRecoveryTargetProfile", ""
	}
	target, err := decodeAsset[targetSpec](l.TargetProfile, targetKind, profileName, targetNS)
	if err != nil {
		return err
	}
	if target.Isolation != "private" || target.Storage.Encryption != "required" || target.Storage.Lifetime != "request" {
		return errors.New("expected a private recovery target with encrypted request-scoped storage")
	}
	if (l.Phase == "restore" || l.Phase == "verify") && l.Binding != "" && !target.hasBinding(l.Binding) {
		return errors.New("requested binding is absent from the frozen target profile")
	}
	for k := range l.Scalars {
		if field, ok := strings.CutPrefix(k, "target."); ok {
			name, _, _ := strings.Cut(field, ".")
			if !target.hasBinding(name) {
				return errors.New("target scalar is absent from the frozen target profile")
			}
		}
	}
	return nil
}
