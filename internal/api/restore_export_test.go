package api_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A Restore request saved for an offline restore names the API group of the release it was exported from: an earlier
// release's request still validates, by its kind and version, so the emergency path restores from it.
func TestASavedRestoreRequestOfAnEarlierGroupValidates(t *testing.T) {
	point := "sha256:" + strings.Repeat("a", 64)
	for apiVersion, ok := range map[string]bool{
		api.Group + "/" + api.Version:           true,
		"backup.earlier.example/" + api.Version: true,
		"backup.earlier.example/v1alpha1":       true, // earlier releases exported their requests as v1alpha1
		"backup.earlier.example/v1beta1":        false,
	} {
		t.Run(apiVersion, func(t *testing.T) {
			raw := `{"apiVersion":"` + apiVersion + `","kind":"Restore","metadata":{"namespace":"shop","name":"drill","uid":"r-1"},
				"spec":{"mode":"drill","dataSetRef":{"name":"orders"},"recoveryPointRef":{"id":"` + point + `"},
				"authorization":{"cluster":"alpha","dataSetUID":"ds-1","dataSetGeneration":1,"subjectUID":"s-1","requestedBy":"alice"}}}`
			var r api.StoredRestore
			if err := json.Unmarshal([]byte(raw), &r); err != nil {
				t.Fatal(err)
			}
			if err := r.Validate(); (err == nil) != ok {
				t.Fatalf("a saved request of %s: %v", apiVersion, err)
			}
		})
	}
}
