package procedure

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/enrollment"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Step requests carry run-specific inputs. Command, runtime, profile and binding come from the pinned catalog.
type stepRequest struct {
	Phase           string                  `json:"phase"`
	Index           int                     `json:"stepIndex"`
	RunID           string                  `json:"runID"`
	Timeout         string                  `json:"timeout"`
	RecoveryPointID string                  `json:"recoveryPointID,omitempty"`
	InheritEnv      []string                `json:"inheritEnv,omitempty"`
	Scalars         map[string]string       `json:"scalars,omitempty"`
	Inputs          map[string]fileEvidence `json:"fileEvidence,omitempty"`
	SecretRecipient string                  `json:"secretRecipient,omitempty"`
}

func decodeDocument(raw []byte, to any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(to); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("trailing data after JSON document")
	}
	return nil
}

// ReplacementKey names a frozen runtime and its image: a Replacement replaces exactly that runtime's image.
type ReplacementKey struct {
	Kind, Namespace, Name, Digest string
}

// Replacement is a runtime that declares a frozen runtime's image replaced: the live object of the same kind and name,
// projected as a catalog freezes it.
type Replacement struct {
	Runtime *unstructured.Unstructured
	Reason  string
}

// Replaced is the frozen image digest a launch document's runtime replaces, empty when it runs the frozen one.
func Replaced(doc []byte) (string, error) {
	var l struct {
		ReplacedRuntime string `json:"replacedRuntime"`
	}
	err := json.Unmarshal(doc, &l)
	return l.ReplacedRuntime, err
}

// Prepare constructs a worker launch document from a pinned source catalog and validates it before publication. A step
// whose frozen runtime and image are a key of replacements runs that replacement instead, when the replacement is a runtime of
// the same kind and name that lists the frozen digest in its spec.replaces; the document records the frozen digest.
func Prepare(catalog []byte, pin string, request []byte, replacements map[ReplacementKey]Replacement) ([]byte, string, error) {
	if pin != fmt.Sprintf("sha256:%x", sha256.Sum256(catalog)) {
		return nil, "", errors.New("frozen catalog digest mismatch")
	}
	var c enrollment.CaptureCatalog
	if err := decodeDocument(catalog, &c); err != nil {
		return nil, "", fmt.Errorf("decode frozen catalog: %w", err)
	}
	if c.Version != 1 || c.Cluster == "" || c.SubjectUID == "" || c.DataSet == nil || c.Procedure == nil || c.Profile == nil {
		return nil, "", errors.New("incomplete or unsupported capture catalog")
	}
	var q stepRequest
	if err := decodeDocument(request, &q); err != nil {
		return nil, "", fmt.Errorf("decode step request: %w", err)
	}
	var spec recipe
	if err := api.Decode(c.Procedure.Object, &spec, "spec"); err != nil {
		return nil, "", err
	}
	a, ref, err := spec.actionAt(q.Phase, q.Index)
	if err != nil {
		return nil, "", err
	}
	l := launch{Version: 2, Phase: q.Phase, Index: q.Index, RunID: q.RunID, Timeout: q.Timeout, RecoveryPointID: q.RecoveryPointID, InheritEnv: q.InheritEnv, Scalars: q.Scalars, Inputs: q.Inputs, Binding: a.Bind, SecretRecipient: q.SecretRecipient}
	if l.DataSet, err = json.Marshal(c.DataSet); err != nil {
		return nil, "", err
	}
	if l.Procedure, err = json.Marshal(c.Procedure); err != nil {
		return nil, "", err
	}
	if l.TargetProfile, err = json.Marshal(c.Profile); err != nil {
		return nil, "", err
	}
	for _, rt := range c.Runtimes {
		if rt == nil {
			return nil, "", errors.New("missing runtime declaration")
		}
		if rt.GetKind() != ref.Kind || rt.GetName() != ref.Name {
			continue
		}
		if l.RuntimeResource != nil {
			return nil, "", errors.New("ambiguous runtime declaration")
		}
		var image imageSpec
		if err := api.Decode(rt.Object, &image, "spec"); err != nil {
			return nil, "", err
		}
		if r, ok := replacements[ReplacementKey{Kind: rt.GetKind(), Namespace: rt.GetNamespace(), Name: rt.GetName(), Digest: image.Image.Digest}]; ok {
			if err := replaces(r.Runtime, rt, image.Image.Digest); err != nil {
				return nil, "", err
			}
			// only what a catalog freezes of a declaration, so the plan never holds the live object's volatile fields
			projected, err := enrollment.ProjectDeclaration(r.Runtime)
			if err != nil {
				return nil, "", err
			}
			l.ReplacedRuntime = image.Image.Digest
			rt = projected
			if err := api.Decode(rt.Object, &image, "spec"); err != nil {
				return nil, "", err
			}
		}
		l.Runtime = runtimeSelection{Kind: ref.Kind, Name: ref.Name, Digest: image.Image.Digest}
		if l.RuntimeResource, err = json.Marshal(rt); err != nil {
			return nil, "", err
		}
	}
	if l.RuntimeResource == nil {
		return nil, "", errors.New("declared runtime missing from capture catalog")
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return nil, "", err
	}
	stepPin := fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	if _, err := Inspect(raw, stepPin); err != nil {
		return nil, "", err
	}
	return raw, stepPin, nil
}

// replaces checks that live, a runtime of the frozen one's kind and name, declares the frozen image digest replaced and
// runs another.
func replaces(live, frozen *unstructured.Unstructured, digest string) error {
	if live == nil || live.GetKind() != frozen.GetKind() || live.GetName() != frozen.GetName() || live.GetNamespace() != frozen.GetNamespace() {
		return errors.New("a runtime replacement must be the frozen runtime's own declaration")
	}
	var spec struct {
		Image struct {
			Digest string `json:"digest"`
		} `json:"image"`
		Replaces []api.RuntimeReplacement `json:"replaces"`
	}
	if err := api.Decode(live.Object, &spec, "spec"); err != nil {
		return err
	}
	if !digestPattern.MatchString(spec.Image.Digest) || !slices.ContainsFunc(spec.Replaces, func(r api.RuntimeReplacement) bool { return r.Digest == digest }) {
		return errors.New("the runtime does not declare the frozen image replaced")
	}
	// a runtime that names its own image replaces only its earlier declarations of it, never the one it is
	if spec.Image.Digest == digest {
		projected, err := enrollment.ProjectDeclaration(live)
		if err != nil {
			return err
		}
		if !SpecsDiffer(projected, frozen) {
			return errors.New("the runtime replaces its own image only for another declaration of it")
		}
	}
	return nil
}

// SpecsDiffer reports whether two runtime declarations differ in anything their steps run with, their specs but the
// list of what they replace: a runtime that names its own image replaces only declarations that differ.
func SpecsDiffer(a, b *unstructured.Unstructured) bool {
	strip := func(u *unstructured.Unstructured) any {
		spec, _ := u.Object["spec"].(map[string]any)
		out := make(map[string]any, len(spec))
		for k, v := range spec {
			if k != "replaces" {
				out[k] = v
			}
		}
		return out
	}
	x, errX := json.Marshal(strip(a))
	y, errY := json.Marshal(strip(b))
	return errX != nil || errY != nil || !bytes.Equal(x, y)
}

// SpecDigest is the SHA-256 of a frozen declaration's spec as JSON with sorted keys: the name of a procedure generation
// that outlives its object, which a replacing procedure may declare (spec.replaces digest).
func SpecDigest(declaration *unstructured.Unstructured) (string, error) {
	spec, ok := declaration.Object["spec"].(map[string]any)
	if !ok {
		return "", errors.New("the declaration has no spec")
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), nil
}
