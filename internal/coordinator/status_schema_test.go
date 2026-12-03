package coordinator

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// jsonFields are the JSON names of a struct's fields, with those of embedded structs.
func jsonFields(t reflect.Type) []string {
	var names []string
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Anonymous && name == "" {
			names = append(names, jsonFields(f.Type)...)
			continue
		}
		if name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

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
		kept := jsonFields(pair.kept)
		for _, field := range jsonFields(pair.written) {
			if !slices.Contains(kept, field) && !slices.Contains(pair.never, field) {
				t.Errorf("%s: the coordinator writes %s, which the API's schema prunes", pair.name, field)
			}
		}
	}
}
