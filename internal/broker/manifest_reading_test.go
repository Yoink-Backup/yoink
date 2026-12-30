package broker

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"context"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

type benchImports struct{ place ImportPlace }

func (i benchImports) Place(context.Context, string) (ImportPlace, error) { return i.place, nil }

type imported struct{ benchCluster }

func (imported) Fetchable(context.Context, string, string, string, string) (Source, error) {
	return Source{Import: "old", DataSet: "web/db", To: "web/db"}, nil
}

func post(b *bench, path, token string, body any) (int, []byte) {
	data, _ := json.Marshal(body)
	r, _ := http.NewRequest("POST", path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, r)
	return w.Code, w.Body.Bytes()
}

// The answer to a read carries the manifest once, exactly as stored (pointManifest), which every worker reads.
func TestAReadAnswersWithTheManifestOnce(t *testing.T) {
	b := newBench(t, 3, 1)
	for token, in := range map[string]Read{SealWorker: {DataSet: "db"}, FetchWorker: {DataSet: "db", Point: b.newest}} {
		code, body := post(b, "/v1/read", token, in)
		var fields map[string]json.RawMessage
		var answer ReadAnswer
		if code != http.StatusOK || json.Unmarshal(body, &fields) != nil || json.Unmarshal(body, &answer) != nil {
			t.Fatalf("%s: %d %s", token, code, body)
		}
		if _, twice := fields["manifest"]; twice || repository.PointID(answer.PointManifest) != b.newest {
			t.Errorf("%s: a second manifest %v, or another point's", token, twice)
		}
	}
}

// Where the broker grants something from a manifest's references, or reads another cluster's manifest, it refuses a bad
// reference list. A read and a catalog of the cluster's own point grant nothing from it: the worker or coordinator that
// takes the manifest refuses it (repository.ReadManifest).
func TestWhereReferencesAreCheckedByTheBroker(t *testing.T) {
	b := newBench(t, 3, 1)
	bad := b.damage(t, doubledReference)
	if code, body := post(b, "/v1/objects", FetchWorker, Objects{DataSet: "db", Point: bad, Objects: []ObjectRef{b.part}}); code == http.StatusOK {
		t.Errorf("objects of a point with a doubled reference: %s", body)
	}
	for name, request := range map[string]func() (int, []byte){
		"read":   func() (int, []byte) { return post(b, "/v1/read", FetchWorker, Read{DataSet: "db", Point: bad}) },
		"newest": func() (int, []byte) { return post(b, "/v1/read", SealWorker, Read{DataSet: "db"}) },
		"catalog": func() (int, []byte) {
			return post(b, "/v1/catalog", "coordinator", CatalogRequest{Namespace: "web", DataSet: "db", Point: bad})
		},
	} {
		code, body := request()
		if code != http.StatusOK {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	// the same point through an import
	spec := api.ImportSpec{SourceCluster: "steel", Repositories: []api.ImportRepository{{Site: "s", Bucket: "backups", ObjectBucket: "objects"}},
		DataSets: []api.ImportPair{{From: "web/db", To: "web/db"}}, Expires: b.server.Now().Add(time.Hour).Format(time.RFC3339)}
	b.server.Imports = benchImports{ImportPlace{Spec: spec, Created: b.server.Now(), Identities: map[string]string{"web": "AGE-SECRET-KEY-1"}}}
	b.server.OpenImport = func(_ api.ImportRepository, bucket string, key store.Credentials) (store.Store, error) {
		return b.server.Open(bucket, key)
	}
	b.server.Fetchable, b.server.verdicts.runs = imported{}, nil
	code, body := post(b, "/v1/read", FetchWorker, Read{DataSet: "db", Point: bad})
	if code == http.StatusOK || !strings.Contains(b.log.String(), "reference") {
		t.Errorf("imported read of a point with a doubled reference: %d %s\n%s", code, body, b.log)
	}
}

var damages = map[string]func(*repository.Manifest){"a doubled reference": doubledReference, "a part count of 0": noParts}

// The coordinator starts and seals the next delta on the bounds a chain answers, and hands the predecessor's manifest
// to nobody: a damaged one is refused here, so that the capture fails instead of building on it.
func TestAChainRefusesADamagedManifest(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, 3, 1)
			bad := b.damage(t, damage)
			for _, point := range []string{"", bad} {
				code, body := post(b, "/v1/chain", "coordinator", CatalogRequest{Namespace: "web", DataSet: "db", Point: point})
				if code == http.StatusOK || !strings.Contains(b.log.String(), "reference") {
					t.Errorf("chain of %q: %d %s\n%s", point, code, body, b.log)
				}
			}
		})
	}
}

func TestAPickFailsOnADamagedManifest(t *testing.T) {
	for name, damage := range damages {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, 3, 1)
			b.damage(t, damage)
			code, body := post(b, "/v1/pick", "coordinator", PickRequest{Namespace: "web", DataSet: "db", Select: "oldest", Seed: "1", Before: b.server.Now()})
			var answer PickAnswer
			if code != http.StatusOK || json.Unmarshal(body, &answer) != nil || answer.Point != "" || answer.Failed == "" {
				t.Errorf("pick: %d %s", code, body)
			}
		})
	}
}
