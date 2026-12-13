package coordinator

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// What the coordinator writes into a status is what the CRD's schema keeps: a field its own struct has that the API
// type lacks is pruned by the API server, so whatever reads it back finds nothing (2026-12-02: the listing's
// observation of an open copy, which the exposure metric reads from the DataSet's openCopies, and a Restore's
// exposedRelease, were dropped, and the metric rose only once a release began).
func TestEveryStatusFieldTheCoordinatorWritesIsInTheAPI(t *testing.T) {
	for _, pair := range []struct {
		name          string
		written, kept reflect.Type
		// fields the coordinator's struct holds that never reach that status, and why
		never []string
	}{
		{"DataSet status.external.openCopies", reflect.TypeFor[ExternalCopy](), reflect.TypeFor[v1alpha2.DataSetExternalCopy](),
			[]string{"confirmedGone"}}, // a confirmed copy is not open: changeCopies leaves it out of openCopies
		{"Restore status.external", reflect.TypeFor[restoreExternal](), reflect.TypeFor[v1alpha2.RestoreExternal](), nil},
		{"Backup status", reflect.TypeFor[RunStatus](), reflect.TypeFor[v1alpha2.BackupStatus](), nil},
		{"DataSet status, the subject's readiness", reflect.TypeFor[subjectRecord](), reflect.TypeFor[v1alpha2.DataSetStatus](), nil},
		{"Restore status.external.copy", reflect.TypeFor[externalpoints.Copy](), reflect.TypeFor[v1alpha2.RestoreExternalCopy](), nil},
		{"Restore status.external.point", reflect.TypeFor[restoreExternalPoint](), reflect.TypeFor[v1alpha2.RestoreExternalPoint](), nil},
	} {
		for _, field := range pruned(pair.written, pair.kept, "") {
			if !slices.Contains(pair.never, field) {
				t.Errorf("%s: the coordinator writes %s, which the API's schema prunes", pair.name, field)
			}
		}
	}
}

// pruned are the fields of written, nested ones by their dotted path, that kept lacks: a struct field's own fields are
// compared too (through pointers, slices and maps), since the schema prunes below the top level as well. A capture
// step's evidence (status.steps[].stdout) whose directory flag the schema pruned was taken for a file the seal could
// not find (stg, 2026-12-13).
func pruned(written, kept reflect.Type, prefix string) []string {
	var out []string
	keptFields := fieldTypes(kept)
	for name, wt := range fieldTypes(written) {
		kt, ok := keptFields[name]
		if !ok {
			out = append(out, prefix+name)
			continue
		}
		if w, k := element(wt), element(kt); w.Kind() == reflect.Struct && k.Kind() == reflect.Struct && w.PkgPath() != "time" {
			out = append(out, pruned(w, k, prefix+name+".")...)
		}
	}
	slices.Sort(out)
	return out
}

// fieldTypes are a struct's fields by JSON name, with those of embedded structs.
func fieldTypes(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" {
			for n, ft := range fieldTypes(element(f.Type)) {
				out[n] = ft
			}
			continue
		}
		if name != "" && name != "-" {
			out[name] = f.Type
		}
	}
	return out
}

// element is a type without its pointers, slices and maps.
func element(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	return t
}
