package worker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// sealPicked seals one point of the catalog at the broker's clock.
func sealPicked(t *testing.T, p *platform, point, catalog string, at time.Time) worker.Sealed {
	t.Helper()
	p.server.Now = func() time.Time { return at }
	job := p.job(t, "web-app-seal")
	job.Now = func() time.Time { return at }
	sealed, err := job.Seal(context.Background(), worker.SealInput{
		Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(catalog),
		Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func pick(t *testing.T, p *platform, token, selection, seed string, before time.Time) (int, broker.PickAnswer) {
	t.Helper()
	code, body := call(t, p, token, "/v1/pick", broker.PickRequest{Namespace: "web-app", DataSet: "orders", Select: selection, Seed: seed, Before: before})
	var answer broker.PickAnswer
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &answer); err != nil {
			t.Fatalf("pick answer %s: %v", body, err)
		}
	}
	return code, answer
}

// The coordinator has the broker pick a kept point for a random restore test: the same seed picks the same point, also
// after newer points were sealed, seeds reach every point, and a point of a format no restore reads is never picked.
func TestTheBrokerPicksAKeptPointBySeed(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	day := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	const plain = `{"version":1,"procedure":{"spec":{}}}`
	retired := sealPicked(t, p, point, `{"version":1,"procedure":{"spec":{"artifacts":{"bucket":{"type":"versionedObjectSet"}}}}}`, day)
	first := sealPicked(t, p, point, plain, day.Add(time.Hour))
	second := sealPicked(t, p, point, plain, day.Add(2*time.Hour))
	third := sealPicked(t, p, point, plain, day.Add(3*time.Hour))
	p.server.Now = time.Now
	before := day.Add(3*time.Hour + time.Minute)
	p.server.Config.LockDays = 30

	picked := map[string]string{}
	seen := map[string]bool{}
	for i := range 64 {
		seed := fmt.Sprint("ds-orders/", i)
		code, answer := pick(t, p, "coordinator", "random", seed, before)
		if code != http.StatusOK {
			t.Fatalf("pick: %d", code)
		}
		picked[seed], seen[answer.Point] = answer.Point, true
		if want := map[string]string{first.Point: first.Run, second.Point: second.Run, third.Point: third.Run}[answer.Point]; want == "" || want != answer.Run {
			t.Fatalf("picked %+v, which is no restorable point", answer)
		}
	}
	if len(seen) != 3 || seen[retired.Point] {
		t.Fatalf("64 seeds reach each of the three restorable points and no other: %v", seen)
	}

	// a point sealed after the slot started changes no choice
	sealPicked(t, p, point, plain, day.Add(4*time.Hour))
	p.server.Now = time.Now
	for seed, want := range picked {
		if _, answer := pick(t, p, "coordinator", "random", seed, before); answer.Point != want {
			t.Fatalf("seed %s picked %s, then %s", seed, want, answer.Point)
		}
	}
	// a data set whose points are all newer than the slot's start still gets one
	if code, answer := pick(t, p, "coordinator", "random", "s", day.Add(-time.Hour)); code != http.StatusOK || answer.Point == "" {
		t.Fatalf("no point older than the slot: %d %+v", code, answer)
	}
	if code, _ := pick(t, p, "web-app-seal", "random", "s", before); code != http.StatusForbidden {
		t.Fatalf("the seal account picked a point: %d", code)
	}
	if code, answer := pick(t, p, "coordinator", "oldest", "s", before); code != http.StatusOK || answer.Point != first.Point || answer.Run != first.Run {
		t.Fatalf("the oldest restorable point: %d %+v", code, answer)
	}

	// a point whose lock ends before a restore test of it surely has is never picked: the lock is 30 days from the run,
	// and a test gets a day
	p.server.Now = func() time.Time { return day.Add(time.Hour).AddDate(0, 0, 29).Add(time.Minute) }
	if _, answer := pick(t, p, "coordinator", "oldest", "s", before); answer.Point != second.Point {
		t.Fatalf("the first point's lock ends within a day: %+v", answer)
	}
	for i := range 32 {
		if _, answer := pick(t, p, "coordinator", "random", fmt.Sprint(i), before); answer.Point == first.Point {
			t.Fatal("picked a point that may expire during its test")
		}
	}
	p.server.Now = func() time.Time { return day.AddDate(0, 0, 40) }
	if code, answer := pick(t, p, "coordinator", "oldest", "s", before); code != http.StatusOK || answer.Point != "" || !strings.Contains(answer.Why, "stays kept") {
		t.Fatalf("no point qualifies: %d %+v", code, answer)
	}
	p.server.Now = time.Now
	p.server.Config.LockDays = 0
	if code, answer := pick(t, p, "coordinator", "oldest", "s", before); code != http.StatusOK || answer.Point != "" || !strings.Contains(answer.Why, "--backup-lock-days") {
		t.Fatalf("a broker that does not know the lock picks none: %d %+v", code, answer)
	}
}

// A point whose manifest or catalog cannot be read is what a test of it should reveal: the broker names it and picks no
// other in its place.
func TestTheBrokerNamesAPointItCannotRead(t *testing.T) {
	p, point := sealPlatform(t)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Config.LockDays = 30
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	day := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	const plain = `{"version":1,"procedure":{"spec":{}}}`
	first := sealPicked(t, p, point, plain, day)
	sealPicked(t, p, point, plain, day.Add(time.Hour))
	p.server.Now = time.Now
	damaged := 0
	for _, key := range p.srv.Keys(siteABackups) {
		if strings.Contains(key, first.Run) && strings.HasSuffix(key, repository.ManifestName) {
			p.srv.Store(siteABackups, key, []byte("damaged"), day, nil)
			damaged++
		}
	}
	code, answer := pick(t, p, "coordinator", "oldest", "s", day.Add(2*time.Hour))
	if damaged != 1 || code != http.StatusOK || answer.Point != "" || answer.Failed != "the manifest of the point of run "+first.Run+" cannot be read" {
		t.Fatalf("damaged %d: %d %+v", damaged, code, answer)
	}
}
