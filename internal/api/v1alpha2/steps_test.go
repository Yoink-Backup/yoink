package v1alpha2

import (
	"reflect"
	"strings"
	"testing"
)

// jsonFields are a struct type's JSON field names.
func jsonFields(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		out[name] = true
	}
	return out
}

// An into's step is a command step like a capture's, or a materialize step: it takes every setting a command step
// takes, so none goes missing when the command step gains one.
func TestAnIntoStepTakesEverySettingOfACommandStep(t *testing.T) {
	into := jsonFields(reflect.TypeFor[ProcedureIntoStep]())
	for name := range jsonFields(reflect.TypeFor[ProcedureStep]()) {
		if !into[name] {
			t.Errorf("an into step lacks %s", name)
		}
	}
}
