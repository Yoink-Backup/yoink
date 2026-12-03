package externalpoints_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

const accessCopy = "yoink-copy-000000000001"

func accessPlan() externalpoints.AccessPlan {
	return externalpoints.AccessPlan{CopyID: "copy-1", CopyName: accessCopy, Access: externalpoints.AccessMapping{
		From: "instance.json", ID: "id", Name: "name", Public: &externalpoints.Condition{Items: "endpoints", Path: "private_network", Absent: true},
		Restricted: &externalpoints.RestrictionMapping{From: "acl.json", Address: "ip"}, AllowedAddresses: []string{"192.0.2.0/24"},
	}}
}

func accessWork(t *testing.T, files map[string]string) string {
	t.Helper()
	work := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return work
}

// The access action's reading of one copy is known only for exactly that copy: restricted when its access list lies
// within the allowed addresses, exposed when it admits more, and unknown, which counts as exposed, when a file is
// missing, the list cannot be read or the object is another.
func TestAnAccessReadingCountsOnlyForItsCopy(t *testing.T) {
	public := `{"id": "copy-1", "name": "` + accessCopy + `", "endpoints": [{"ip": "203.0.113.7"}]}`
	for name, tc := range map[string]struct {
		files                   map[string]string
		known, exposed, restric bool
	}{
		"restricted":        {files: map[string]string{"instance.json": public, "acl.json": `[{"ip": "192.0.2.10/32"}]`}, known: true, restric: true},
		"open":              {files: map[string]string{"instance.json": public, "acl.json": `[{"ip": "0.0.0.0/0"}]`}, known: true, exposed: true},
		"no access list":    {files: map[string]string{"instance.json": public}, known: true, exposed: true},
		"private":           {files: map[string]string{"instance.json": `{"id": "copy-1", "name": "` + accessCopy + `", "endpoints": [{"private_network": {}}]}`}, known: true},
		"no file":           {files: map[string]string{}, exposed: true},
		"another object":    {files: map[string]string{"instance.json": `{"id": "live-1", "name": "orders", "endpoints": []}`, "acl.json": `[{"ip": "192.0.2.10/32"}]`}, exposed: true},
		"another copy's ID": {files: map[string]string{"instance.json": `{"id": "copy-2", "name": "` + accessCopy + `"}`, "acl.json": `[]`}, exposed: true},
		"a failed step":     {files: map[string]string{"instance.json": public, ".yoink": ""}, exposed: true},
	} {
		t.Run(name, func(t *testing.T) {
			work := accessWork(t, map[string]string{})
			for f, c := range tc.files {
				if f == ".yoink" {
					if err := os.MkdirAll(filepath.Join(work, ".yoink"), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(work, ".yoink", "failed.json"), []byte(`{"step": "access-1", "message": "transient state"}`), 0o600); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(filepath.Join(work, f), []byte(c), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			a := externalpoints.ReadAccess(accessPlan(), work)
			if a.Known != tc.known || a.Exposed() != tc.exposed || a.Restricted != tc.restric || (!a.Known && a.Unknown == "") {
				t.Fatalf("%+v", a)
			}
		})
	}
}

// The access report carries the one reading to the coordinator; a report of another copy, or of none, is unknown.
func TestAnAccessReportReadsBackOnlyForItsCopy(t *testing.T) {
	work := accessWork(t, map[string]string{"instance.json": `{"id": "copy-1", "name": "` + accessCopy + `", "endpoints": [{"ip": "203.0.113.7"}]}`, "acl.json": `[{"ip": "192.0.2.10/32"}]`})
	var b bytes.Buffer
	b.WriteString("a line of the program's own\n")
	if err := externalpoints.ReportAccess(accessPlan(), work, &b); err != nil {
		t.Fatal(err)
	}
	if a := externalpoints.ReadAccessReport(strings.NewReader(b.String()), "copy-1", accessCopy); !a.Known || a.Exposed() {
		t.Fatalf("the reading: %+v", a)
	}
	if a := externalpoints.ReadAccessReport(strings.NewReader(b.String()), "copy-2", accessCopy); a.Known || !a.Exposed() {
		t.Fatalf("another copy's: %+v", a)
	}
	if a := externalpoints.ReadAccessReport(strings.NewReader(b.String()+b.String()), "copy-1", accessCopy); a.Known {
		t.Fatalf("two readings: %+v", a)
	}
	if a := externalpoints.ReadAccessReport(strings.NewReader(""), "copy-1", accessCopy); a.Known || !a.Exposed() {
		t.Fatalf("no reading: %+v", a)
	}
}

// A hold container names the copy it holds for once; the coordinator takes it only under the expected name.
func TestAHoldNamesItsCopyOnce(t *testing.T) {
	var b bytes.Buffer
	if err := externalpoints.WriteHold(&b, externalpoints.HoldCopy{ID: "copy-1", Name: accessCopy}); err != nil {
		t.Fatal(err)
	}
	if c, ok := externalpoints.ReadHold(strings.NewReader("noise\n"+b.String()), accessCopy); !ok || c.ID != "copy-1" {
		t.Fatalf("the hold: %+v %v", c, ok)
	}
	if _, ok := externalpoints.ReadHold(strings.NewReader(b.String()), "yoink-copy-000000000002"); ok {
		t.Fatal("another copy's hold")
	}
	if _, ok := externalpoints.ReadHold(strings.NewReader(b.String()+b.String()), accessCopy); ok {
		t.Fatal("two lines")
	}
}
