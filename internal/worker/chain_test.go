package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// sealChained seals one delta point that covers [from, to) at the broker's clock.
func sealChained(t *testing.T, p *platform, point string, at time.Time, from, to string) worker.Sealed {
	t.Helper()
	p.server.Now = func() time.Time { return at }
	job := p.job(t, "web-app-seal")
	job.Now = func() time.Time { return at }
	sealed, err := job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")}, Chain: &repository.Chain{From: from, To: to},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func chainOf(t *testing.T, p *platform, token, point string) (int, broker.ChainAnswer) {
	t.Helper()
	code, body := call(t, p, token, "/v1/chain", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: point})
	var answer broker.ChainAnswer
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &answer); err != nil {
			t.Fatalf("chain answer %s: %v", body, err)
		}
	}
	return code, answer
}

func TestTheCoordinatorReadsWhereAPointAndTheOneBeforeItEnd(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	day := time.Now().UTC().Truncate(time.Hour)
	first := sealChained(t, p, point, day.Add(-2*time.Hour), "", "1000")
	second := sealChained(t, p, point, day.Add(-time.Hour), "1000", "2000")
	p.server.Now = time.Now

	// before a capture: the newest point's end, which the next delta starts at
	code, answer := chainOf(t, p, "coordinator", "")
	if code != http.StatusOK || answer.Previous == nil || answer.Previous.To != "2000" || answer.Previous.Run != second.Run || answer.Point != nil {
		t.Fatalf("newest: %d %+v", code, answer)
	}
	// for a restore of the second point: its own bounds and the first point's
	code, answer = chainOf(t, p, "coordinator", second.Point)
	if code != http.StatusOK || answer.Point == nil || answer.Point.From != "1000" || answer.Point.To != "2000" ||
		answer.Previous == nil || answer.Previous.To != "1000" || answer.Previous.Run != first.Run {
		t.Fatalf("second: %d %+v", code, answer)
	}
	// the first point has none before it
	code, answer = chainOf(t, p, "coordinator", first.Point)
	if code != http.StatusOK || answer.Point == nil || answer.Point.From != "" || answer.Point.To != "1000" || answer.Previous != nil {
		t.Fatalf("first: %d %+v", code, answer)
	}
	// only the coordinator reads chains
	if code, _ := chainOf(t, p, "web-app-seal", ""); code != http.StatusForbidden {
		t.Fatalf("the seal account read a chain: %d", code)
	}
}

func TestASealRefusesAChainValueThatIsNoShortWord(t *testing.T) {
	p, point := sealPlatform(t)
	job := p.job(t, "web-app-seal")
	_, err := job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1,"procedure":{"spec":{}}}`),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")}, Chain: &repository.Chain{From: "a b", To: "2000"},
	})
	if err == nil {
		t.Fatal("sealed a chain bound with a space")
	}
}
