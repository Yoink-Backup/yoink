package repository

import (
	"encoding/json"
	"strings"
	"testing"
)

// The header of a manifest is the manifest without its references, checked like it in everything else.
func TestAManifestsHeaderIsAllOfItButTheReferences(t *testing.T) {
	d := DataSet{Cluster: "steel", Namespace: "web", Name: "db"}
	id := strings.Repeat("a", 32)
	m := &Manifest{Format: Format, Kind: KindProcedure, DataSet: d, Run: "20261201t040000z", Tier: "T2", Recipients: []string{"r"},
		Payload: Payload{Format: PointArchive, Parts: []Part{{Name: PartName(0), Size: 1, SHA256: "x"}}},
		Checks:  map[string]string{"files": "1"}, References: []string{id}, ReferencePartCounts: []int{2}}
	encode := func() []byte {
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	whole, err := ReadManifest(encode())
	if err != nil {
		t.Fatal(err)
	}
	header, err := ReadManifestHeader(encode())
	if err != nil {
		t.Fatal(err)
	}
	whole.References, whole.ReferencePartCounts = nil, nil
	want, _ := json.Marshal(whole)
	if got, _ := json.Marshal(header); string(got) != string(want) {
		t.Errorf("header %s, want %s", got, want)
	}
	// references are not checked
	m.ReferencePartCounts = []int{0}
	if _, err := ReadManifest(encode()); err == nil {
		t.Error("ReadManifest takes a part count of 0")
	}
	if _, err := ReadManifestHeader(encode()); err != nil {
		t.Error(err)
	}
	// everything else is
	m.Payload.Parts[0].SHA256 = ""
	if _, err := ReadManifestHeader(encode()); err == nil {
		t.Error("the header of a manifest whose part has no checksum")
	}
	if _, err := ReadManifestHeader([]byte(`{"references":[`)); err == nil {
		t.Error("the header of no JSON")
	}
}
