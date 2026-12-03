package worker_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// writeKeys writes a keysFrom file of an earlier restore step.
func writeKeys(t *testing.T, keys ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "keys.json")
	if keys == nil {
		keys = []string{}
	}
	raw, _ := json.Marshal(map[string]any{"keys": keys})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A step that names the keys it needs gets exactly those written, while every object of the set is still checked.
func TestAMaterializeWritesOnlyTheKeysAnEarlierStepChoseAndChecksTheWholeSet(t *testing.T) {
	m := fetchObjectSet(t, setObjects)
	dir := t.TempDir()
	written := filepath.Join(t.TempDir(), "written.json")
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: dir,
		KeysFrom: writeKeys(t, "dir/sub/big.bin"), Written: written})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "dir/sub/big.bin")); err != nil || string(got) != setObjects["dir/sub/big.bin"] {
		t.Fatalf("the chosen key: %v", err)
	}
	for _, other := range []string{"a.bin", "dir/empty.marker"} {
		if _, err := os.Stat(filepath.Join(dir, other)); err == nil {
			t.Errorf("%s was written though no step chose it", other)
		}
	}
	if done.Verified != len(setObjects) || done.Written != 1 || done.Sampled {
		t.Fatalf("result %+v", done)
	}
	raw, _ := os.ReadFile(written)
	if !strings.Contains(string(raw), "dir/sub/big.bin") || strings.Contains(string(raw), "a.bin") {
		t.Fatalf("written inventory %s", raw)
	}
}

func TestAMaterializeWritesTheChosenKeysIntoATargetBucket(t *testing.T) {
	m := fetchObjectSet(t, setObjects)
	target := m.target()
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target,
		KeysFrom: writeKeys(t, "a.bin", "dir/empty.marker")})
	if err != nil {
		t.Fatal(err)
	}
	if m.s.p.srv.Object(targetBucket, "a.bin") == nil || m.s.p.srv.Object(targetBucket, "dir/empty.marker") == nil || m.s.p.srv.Object(targetBucket, "dir/sub/big.bin") != nil {
		t.Fatal("the target holds other keys than the chosen ones")
	}
	if done.Verified != len(setObjects) || done.Written != 2 {
		t.Fatalf("result %+v", done)
	}
}

// A chosen key the set lacks, a key chosen twice or a file that is no list of keys fails the step as a wrong
// declaration, and its error names no key.
func TestAMaterializeRefusesAChoiceOfKeysItCannotWrite(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	garbage := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(garbage, []byte(`{"keys": "customer-4711"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{
		"a key the set lacks": writeKeys(t, "customer-4711/invoice.pdf"),
		"a key twice":         writeKeys(t, "a.bin", "a.bin"),
		"no list":             garbage,
		"no file":             filepath.Join(t.TempDir(), "absent.json"),
	} {
		_, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: t.TempDir(), KeysFrom: file})
		if failure.ClassOf(err) != failure.InvalidDeclaration || strings.Contains(err.Error(), "customer-4711") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: m.target(),
		KeysFrom: writeKeys(t, "a.bin"), Sample: &worker.DefaultSample}); err == nil {
		t.Error("a step both sampled and chose its keys")
	}
}

func TestMaterializeRequiresAnExplicitKeyList(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	for _, tc := range []struct {
		name, document string
		valid          bool
	}{
		{"missing list", `{}`, false},
		{"misspelled list", `{"key":["a.bin"]}`, false},
		{"null document", `null`, false},
		{"null list", `{"keys":null}`, false},
		{"empty list", `{"keys":[]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "selection.json")
			if err := os.WriteFile(file, []byte(tc.document), 0o600); err != nil {
				t.Fatal(err)
			}
			done, err := m.job.Materialize(t.Context(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: t.TempDir(), KeysFrom: file})
			if tc.valid {
				if err != nil || done.Verified != 1 || done.Written != 0 {
					t.Fatalf("explicit empty selection: %+v, %v", done, err)
				}
			} else if failure.ClassOf(err) != failure.InvalidDeclaration {
				t.Fatalf("invalid selection: %+v, %v", done, err)
			}
		})
	}
}

// tamperAll replaces every stored part of the set, so that any object the step reads fails it.
func tamperAll(t *testing.T, m *materialized) []repository.BucketObject {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(m.out, repository.ObjectSetEntry("blobs")))
	var index repository.BucketIndex
	if err != nil || json.Unmarshal(raw, &index) != nil {
		t.Fatal(err)
	}
	for _, o := range index.Objects {
		for _, p := range o.Parts {
			m.s.p.srv.Version(siteAObjects, "steel/web-app/orders/"+p.Name, p.VersionID).Body = []byte("age-encryption.org/v1 tampered")
		}
	}
	return index.Objects
}

// A drill of a large set reads back only the stored copies that are due: those stored since the previous drill, and of
// the older ones the slice of this drill's slot. Every other copy was read back by an earlier drill and is skipped.
func TestARotatingMaterializeSkipsTheOlderCopiesOutsideItsSlot(t *testing.T) {
	m := fetchObjectSet(t, setObjects)
	objects := tamperAll(t, m)
	const slices = 1 << 20
	slot := 0
	for {
		taken := false
		for _, o := range objects {
			taken = taken || worker.VerifySlice(o.ID, slices) == slot
		}
		if !taken {
			break
		}
		slot++
	}
	stored := objects[0].StoredAt
	in := worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: t.TempDir(), KeysFrom: writeKeys(t),
		Verify: &worker.Rotation{NewAfter: stored.Add(time.Hour), Slot: slot, Slices: slices}}
	done, err := m.job.Materialize(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if done.Verified != 0 || done.Skipped != len(setObjects) {
		t.Fatalf("result %+v", done)
	}
	// a copy stored since the previous drill is read back, and so is every copy of this drill's slot
	for name, rotation := range map[string]worker.Rotation{
		"new copies":   {NewAfter: stored.Add(-time.Hour), Slot: slot, Slices: slices},
		"its own slot": {NewAfter: stored.Add(time.Hour), Slot: worker.VerifySlice(objects[0].ID, slices), Slices: slices},
	} {
		in.Verify, in.Dir = &rotation, t.TempDir()
		if _, err := m.job.Materialize(context.Background(), in); failure.ClassOf(err) != failure.VerifyMismatch {
			t.Errorf("%s: the tampered copy was not read: %v", name, err)
		}
	}
}

// A written object is always read and checked, whatever the slot.
func TestARotatingMaterializeChecksEveryObjectItWrites(t *testing.T) {
	m := fetchObjectSet(t, map[string]string{"a.bin": "alpha"})
	objects := tamperAll(t, m)
	in := worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Dir: t.TempDir(),
		Verify: &worker.Rotation{NewAfter: objects[0].StoredAt.Add(time.Hour), Slot: worker.VerifySlice(objects[0].ID, 2) ^ 1, Slices: 2}}
	if _, err := m.job.Materialize(context.Background(), in); failure.ClassOf(err) != failure.VerifyMismatch {
		t.Fatalf("a written object was not checked: %v", err)
	}
}
