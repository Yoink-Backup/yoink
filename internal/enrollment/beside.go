package enrollment

import (
	"errors"
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// BesideStore is a procedure's spec.beside.store: how a Restore in mode beside creates the new store it restores into,
// next to the live data, where the namespace's apps may reach it. That is safe only for a kind whose data is inert
// without its app (a database, a bucket, a state file). A kind whose restore runs the restored service itself (a
// secrets store, an identity provider, a source code host) restores in a restore test, into a target proven
// unreachable, or by a switch of the store's owner. A procedure that declares nothing refuses beside.
type BesideStore struct {
	// Copy are the fields of the subject's spec the new store takes over, as dot-separated paths below spec.
	Copy []string `json:"copy,omitempty"`
}

// besideFieldPath is a field of a subject's spec, as the CRD's pattern for spec.beside.store.copy states it.
var besideFieldPath = regexp.MustCompile(`^spec(\.[A-Za-z_][A-Za-z0-9_-]*)+$`)

// Beside returns how the procedure creates a beside's new store, nil when it declares no beside. A declaration without
// its store, with a field outside the subject's spec, or without the into steps that write into the new store is an
// error.
func Beside(proc *unstructured.Unstructured) (*BesideStore, error) {
	raw, found, err := unstructured.NestedFieldNoCopy(proc.Object, "spec", "beside")
	if err != nil || !found {
		return nil, err
	}
	declared, ok := raw.(map[string]any)
	if !ok {
		return nil, errors.New("beside is no declaration of the new store")
	}
	if _, ok := declared["store"].(map[string]any); !ok {
		return nil, errors.New("beside declares no store")
	}
	var spec struct {
		Beside struct {
			Store BesideStore `json:"store"`
		} `json:"beside"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	store := spec.Beside.Store
	for _, p := range store.Copy {
		if !besideFieldPath.MatchString(p) || len(p) > 256 {
			return nil, fmt.Errorf("beside's store copies %q, which names no field below the subject's spec", p)
		}
	}
	steps, _, err := unstructured.NestedSlice(proc.Object, "spec", "actions", "into")
	if err != nil {
		return nil, err
	}
	if len(steps) == 0 {
		return nil, errors.New("beside declares no into steps (actions.into) to write into its new store")
	}
	return &store, nil
}

// BesideRefusedError refuses a Restore in mode beside of a kind whose procedure does not declare beside.
type BesideRefusedError struct {
	Procedure Procedure
}

func (e BesideRefusedError) Error() string {
	return fmt.Sprintf("%s %s does not declare beside: beside restores only kinds whose data is inert without its app; restore this kind as a restore test or a switch",
		e.Procedure.Kind, e.Procedure.Name)
}
