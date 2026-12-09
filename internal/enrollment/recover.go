package enrollment

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// RecoverSpec is a procedure's spec.recover: how a Restore in mode recover overwrites the data set's own subject with a
// chosen point, by the procedure's recover steps (actions.recover) through its recoverBindings.
type RecoverSpec struct {
	// Description says in plain words what a recover overwrites and loses; $(point.time) is the chosen point's time.
	Description string `json:"description"`
	// Stopped are the workloads of the subject's namespace that must run no Pod while the recover steps write.
	Stopped []Workload `json:"stopped,omitempty"`
}

// Overwrites is what a recover of a point of run overwrites and loses, as the description says it: $(point.time)
// becomes the time of the run in UTC, or the run itself when it names no time.
func (r RecoverSpec) Overwrites(run string) string {
	when := run
	if t, err := repository.RunTime(run); err == nil {
		when = t.UTC().Format(time.RFC3339)
	}
	return strings.ReplaceAll(r.Description, "$(point.time)", when)
}

// Workload is a Deployment or StatefulSet of a namespace by its kind and name.
type Workload struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

func (w Workload) String() string { return w.Kind + " " + w.Name }

// Recover returns how the procedure recovers its subject, nil when it declares no recover. A declaration without its
// description or its recover steps, recover steps without the declaration, or a stopped workload of another kind than a
// Deployment or StatefulSet is an error.
func Recover(proc *unstructured.Unstructured) (*RecoverSpec, error) {
	steps, _, err := unstructured.NestedSlice(proc.Object, "spec", "actions", "recover")
	if err != nil {
		return nil, err
	}
	raw, found, err := unstructured.NestedFieldNoCopy(proc.Object, "spec", "recover")
	if err != nil {
		return nil, err
	}
	if !found {
		if len(steps) > 0 {
			return nil, errors.New("recover steps (actions.recover) without the recover they belong to (spec.recover)")
		}
		return nil, nil
	}
	if _, ok := raw.(map[string]any); !ok {
		return nil, errors.New("recover is no declaration")
	}
	if len(steps) == 0 {
		return nil, errors.New("recover declares no steps (actions.recover)")
	}
	var spec struct {
		Recover RecoverSpec `json:"recover"`
	}
	if err := api.Decode(proc.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	r := spec.Recover
	if r.Description == "" {
		return nil, errors.New("recover says nothing of what it overwrites (description)")
	}
	for _, w := range r.Stopped {
		if (w.Kind != "Deployment" && w.Kind != "StatefulSet") || w.Name == "" {
			return nil, fmt.Errorf("recover's stopped workload %q is no Deployment or StatefulSet by name", w)
		}
	}
	return &r, nil
}

// RecoverRefusedError refuses a Restore in mode recover of a kind whose procedure does not declare recover.
type RecoverRefusedError struct {
	Procedure Procedure
}

func (e RecoverRefusedError) Error() string {
	return fmt.Sprintf("%s %s does not declare recover: its points restore only as a restore test, beside or into another store", e.Procedure.Kind, e.Procedure.Name)
}
