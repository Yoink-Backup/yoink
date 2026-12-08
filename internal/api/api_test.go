package api_test

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The platform's API group sits below its domain and its keys under it: a label under another domain's key counts for
// nothing.
func TestOnlyTheKeysOfThePlatformsDomainCount(t *testing.T) {
	if api.Group != "backup.yoink-backup.org" {
		t.Fatal(api.Group)
	}
	cases := []struct {
		labels map[string]string
		want   string
	}{
		{map[string]string{"yoink-backup.org/tier": "T1"}, "T1"},
		{map[string]string{"backup.example.com/tier": "T2"}, ""},
		{map[string]string{"yoink-backup.org/tier": "T1", "backup.example.com/tier": "T2"}, "T1"},
		{map[string]string{"other/tier": "T0"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := api.Label(c.labels, "tier"); got != c.want {
			t.Errorf("%v: %q, want %q", c.labels, got, c.want)
		}
	}
	if got := api.Key(api.RecordJob); got != "yoink-backup.org/record-job" {
		t.Fatal(got)
	}
	if api.Restores.Group != api.Group || api.DataSets.Group != api.Group || api.BackupPolicies.Group != api.Group {
		t.Error("the resources are named in the platform's group")
	}
}
