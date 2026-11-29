package enrollment

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The values of a procedure's spec.beside: whether a Restore in mode beside may restore the procedure's kind next to the
// live data, where the namespace's apps may reach it. That is safe only for a kind whose data is inert without its app
// (a database, a bucket, a state file). A kind whose restore runs the restored service itself (a secrets store, an
// identity provider, a source code host) restores as a drill, into a target proven unreachable, or by a switch of the
// store's owner. A procedure that declares nothing refuses beside.
const (
	BesideAllowed = "allowed"
	BesideRefused = "refused"
)

// AllowsBeside reports whether the procedure declares beside allowed; a value that is neither allowed nor refused is
// an error.
func AllowsBeside(proc *unstructured.Unstructured) (bool, error) {
	var spec struct {
		Beside string `json:"beside"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		return false, err
	}
	switch spec.Beside {
	case BesideAllowed:
		return true, nil
	case "", BesideRefused:
		return false, nil
	}
	return false, fmt.Errorf("beside %q is neither %s nor %s", spec.Beside, BesideAllowed, BesideRefused)
}

// BesideRefusedError refuses a Restore in mode beside of a kind whose procedure does not declare beside allowed.
type BesideRefusedError struct {
	Procedure Procedure
}

func (e BesideRefusedError) Error() string {
	return fmt.Sprintf("%s %s does not declare beside allowed: beside restores only kinds whose data is inert without its app; restore this kind as a drill or a switch",
		e.Procedure.Kind, e.Procedure.Name)
}
