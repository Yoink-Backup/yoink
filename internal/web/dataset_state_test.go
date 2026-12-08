package web

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// TestKindWordsShowEveryKindAlike: the console names a data set by its subject's kind as the cluster declares it, the
// same way for every kind, and knows no kind of store to translate.
func TestKindWordsShowEveryKindAlike(t *testing.T) {
	for kind, want := range map[string]string{
		"PostgreSQLDatabase": "PostgreSQLDatabase",
		"Bucket":             "Bucket",
		"OpenTofuStates":     "OpenTofuStates",
		"":                   "Data set",
	} {
		r := dataSetRecord{DataSet: statusview.DataSet{Binding: &statusview.ProcedureBinding{Subject: statusview.ResourceRef{Kind: kind}}}}
		if got := r.KindWords(); got != want {
			t.Errorf("KindWords() of kind %q = %q, want %q", kind, got, want)
		}
	}
}
