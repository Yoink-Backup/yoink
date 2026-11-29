package api_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// A Restore's ID comes from its creation in UTC, and its target is the database's name with the ID, cut to PostgreSQL's
// 63 characters: the restore program and its job name the same target.
func TestARestoresTargetIsNamedAfterItsDatabaseAndID(t *testing.T) {
	id := api.RestoreID(time.Date(2026, 11, 23, 16, 30, 0, 0, time.FixedZone("CET", 3600)))
	if id != "20261123t153000z" {
		t.Fatal(id)
	}
	if got := api.TargetName("signin", id); got != "signin_r20261123t153000z" {
		t.Fatal(got)
	}
	long := strings.Repeat("a", 60)
	if got := api.TargetName(long, id); len(got) != 63 || !strings.HasPrefix(got, strings.Repeat("a", 45)+"_r") {
		t.Fatalf("%s (%d)", got, len(got))
	}
}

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
