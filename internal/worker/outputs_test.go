package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// A point records its capture steps' string outputs in its manifest, so that a restore, verify or into step of any
// later Restore reads them as $(point.outputs.<name>): the coordinator reads them with the point's catalog.
func TestAPointRecordsItsCaptureOutputsForItsRestores(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	job := p.job(t, "web-app-seal")
	sealed, err := job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")}, Outputs: map[string]string{"nativeID": "1795994590_2026_11_29_19.6.2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	code, body := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point})
	if code != http.StatusOK {
		t.Fatalf("catalog: %d %s", code, body)
	}
	var answer broker.CatalogAnswer
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		t.Fatal(err)
	}
	m, err := repository.ReadManifest(answer.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := repository.OutputsOf(m); len(got) != 1 || got["nativeID"] != "1795994590_2026_11_29_19.6.2" {
		t.Fatalf("the point's outputs: %v", got)
	}
}

// The manifest is not encrypted: an output it records is a short word, never data, and a name of the procedure's form.
func TestASealRefusesAnOutputThatIsNoShortWord(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	for _, outputs := range []map[string]string{{"id": "a b"}, {"id": ""}, {"bad/name": "x"}} {
		_, err := job.Seal(context.Background(), worker.SealInput{
			Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
			Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")}, Outputs: outputs,
		})
		if err == nil {
			t.Fatalf("sealed the outputs %v", outputs)
		}
	}
}
