package repository_test

import (
	"encoding/base64"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// The compact reading accepts and refuses what the full one does, with the same errors, and keeps the same facts.
func TestACompactManifestReadsAsTheManifestDoes(t *testing.T) {
	a, b := strings.Repeat("0a", 16), strings.Repeat("f1", 16)
	manifest := func(references string) []byte {
		return []byte(`{"format":1,"kind":"bucket","cluster":"steel","namespace":"shop","dataSet":"orders","run":"20261127t040000z","recipients":["age1x"],` +
			`"payload":{"parts":[{"name":"data/00000.age","size":1,"sha256":"` + base64.StdEncoding.EncodeToString(make([]byte, 32)) + `"}]}` + references + `}`)
	}
	refs := func(ids ...string) string { return `,"references":["` + strings.Join(ids, `", "`) + `"]` }
	counts := func(n string) string { return `,"referencePartCounts":[` + n + `]` }
	for name, raw := range map[string][]byte{
		"no references":     manifest(""),
		"null":              manifest(`,"references":null`),
		"empty":             manifest(`,"references":[ ]`),
		"with counts":       manifest(refs(a, b) + counts("1,70")),
		"without counts":    manifest(refs(a, b, a)),
		"another shape":     manifest(refs(a, "base")),
		"escaped":           manifest(refs(`\u0030` + a[1:])),
		"upper case":        manifest(refs(strings.ToUpper(a))),
		"not strings":       manifest(`,"references":[1]`),
		"not a list":        manifest(`,"references":{}`),
		"twice with counts": manifest(refs(a, a) + counts("1,1")),
		"odd with counts":   manifest(refs("base") + counts("1")),
		"too few counts":    manifest(refs(a, b) + counts("1")),
		"a count of zero":   manifest(refs(a) + counts("0")),
		"no kind":           []byte(`{"cluster":"steel","namespace":"shop","dataSet":"orders","run":"20261127t040000z"}`),
		"no JSON":           []byte(`{"references":[`),
	} {
		want, wantErr := repository.ReadManifest(raw)
		got, list, err := repository.ReadManifestCompact(raw)
		if (err == nil) != (wantErr == nil) || err != nil && err.Error() != wantErr.Error() {
			t.Errorf("%s: %v, want %v", name, err, wantErr)
			continue
		}
		if err != nil {
			continue
		}
		var ids []string
		for i, r := range list {
			switch {
			case r.Valid:
				ids = append(ids, hex.EncodeToString(r.ID[:]))
			case !repository.IsObjectID(want.References[i]):
				ids = append(ids, want.References[i])
			}
		}
		expected := want.References
		if len(expected) == 0 {
			expected = nil
		}
		if !reflect.DeepEqual(ids, expected) {
			t.Errorf("%s: references %v, want %v", name, ids, expected)
		}
		want.References = nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
	}
}
