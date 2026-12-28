package broker

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

func objectID(i int) string {
	return fmt.Sprintf("%032x", i)
}

// A point the cache holds is answered and refused exactly as one it has yet to read, the cluster's own and an import's.
func TestACachedPointAnswersAsAnUncachedOne(t *testing.T) {
	ids := []string{objectID(0xf0), objectID(1), objectID(0xab), objectID(7), objectID(0x80)}
	part := func(id, n int) ObjectRef {
		return ObjectRef{Name: repository.ObjectPartName(ids[id], n), VersionID: "v"}
	}
	requests := []struct {
		name    string
		want    int
		objects []ObjectRef
	}{
		{"the first reference", 200, []ObjectRef{part(0, 0)}},
		{"every reference and part", 200, []ObjectRef{part(0, 0), part(1, 0), part(2, 0), part(2, 1), part(2, 2), part(3, 0), part(4, 0)}},
		{"a part beyond the count", 403, []ObjectRef{part(2, 3)}},
		{"an object not referenced", 403, []ObjectRef{{Name: repository.ObjectPartName(objectID(2), 0), VersionID: "v"}}},
		{"one referenced, one not", 403, []ObjectRef{part(0, 0), {Name: repository.ObjectPartName(objectID(0xff), 0), VersionID: "v"}}},
		{"no object part", 400, []ObjectRef{{Name: "objects/XY/00000.age", VersionID: "v"}}},
		{"no version", 400, []ObjectRef{{Name: repository.ObjectPartName(ids[0], 0)}}},
		{"nothing", 400, nil},
	}
	for _, through := range []string{"own", "import"} {
		t.Run(through, func(t *testing.T) {
			b := newBench(t, len(ids), 1)
			point := b.damage(t, func(m *repository.Manifest) {
				m.References, m.ReferencePartCounts = ids, []int{1, 1, 3, 1, 1}
			})
			if through == "import" {
				spec := api.ImportSpec{SourceCluster: "steel", Repositories: []api.ImportRepository{{Site: "s", Bucket: "backups", ObjectBucket: "objects"}},
					DataSets: []api.ImportPair{{From: "web/db", To: "web/db"}}, Expires: b.server.Now().Add(time.Hour).Format(time.RFC3339)}
				b.server.Imports = benchImports{ImportPlace{Spec: spec, Created: b.server.Now(), Identities: map[string]string{"web": "AGE-SECRET-KEY-1"}}}
				b.server.OpenImport = func(_ api.ImportRepository, bucket string, key store.Credentials) (store.Store, error) {
					return b.server.Open(bucket, key)
				}
				b.server.Fetchable = imported{}
			}
			// what of an answer does not depend on when it was signed
			ask := func(objects []ObjectRef) (int, string) {
				code, body := post(b, "/v1/objects", FetchWorker, Objects{DataSet: "db", Point: point, Objects: objects})
				var answer ObjectsAnswer
				if code != http.StatusOK || json.Unmarshal(body, &answer) != nil {
					return code, string(body)
				}
				return code, fmt.Sprint(slices.Sorted(maps.Keys(answer.Grants)), answer.Identity)
			}
			uncached := make([]string, len(requests))
			for i, r := range requests {
				b.server.points.entries = nil
				code, got := ask(r.objects)
				if code != r.want {
					t.Errorf("uncached, %s: %d %s", r.name, code, got)
				}
				uncached[i] = got
			}
			b.server.points.entries = nil
			ask(requests[0].objects)
			b.store.keys = nil // the manifest is found no more, so only the cache can answer
			for i, r := range requests {
				if code, got := ask(r.objects); code != r.want || got != uncached[i] {
					t.Errorf("cached, %s: %d %s, uncached %s", r.name, code, got, uncached[i])
				}
			}
		})
	}
}

func TestAPointWithoutPartCountsIsRefusedEveryTime(t *testing.T) {
	b := newBench(t, 3, 1)
	point := b.damage(t, func(m *repository.Manifest) { m.ReferencePartCounts = nil })
	for range 2 {
		if code, body := post(b, "/v1/objects", FetchWorker, Objects{DataSet: "db", Point: point, Objects: []ObjectRef{b.part}}); code != http.StatusConflict {
			t.Errorf("%d %s", code, body)
		}
	}
}

// A reference that is no object ID has no compact form: it must not stand for the object whose ID is all zeros.
func TestAReferenceThatIsNoObjectIDGrantsNothing(t *testing.T) {
	counts := newObjectCounts([]repository.Reference{{}}, []int{1})
	if _, ok := counts.of(objectID(0)); ok {
		t.Error("the object of zeros is referenced")
	}
}
