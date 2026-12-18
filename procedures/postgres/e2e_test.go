package postgres_test

// The recipe's end-to-end tests: real points of its procedures, captured in their runtimes' upstream images from a
// real source, sealed, written to a repository and read back by the offline restore, then replayed by
// `yoink --offline replay` into the target profile's recovery service started locally, and into an existing endpoint.
// They need a container engine (podman or docker, YOINK_ENGINE names one) and pull the images from their registries,
// so they run only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job).

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

func TestAPostgreSQLPointReplaysIntoItsRecoveryServiceAndIntoAnExistingServer(t *testing.T) {
	testPostgresReplay(t, false)
}

func TestParallelRestoreWithPartitionTriggers(t *testing.T) {
	testPostgresReplay(t, true)
}

func testPostgresReplay(t *testing.T, parallel bool) {
	l := replaytest.NewLab(t)
	objs := recipe.Objects(t, "postgres")
	restoreSteps := 4
	if parallel {
		objs = parallelObjects(t)
		restoreSteps = 7
	}
	image := recipe.Image(t, objs, "postgres-17-server")
	password := rand.Text()
	source := recipe.Postgres(l, image, password)
	recipe.SQL(l, source, "postgres", "CREATE ROLE shop_owner NOLOGIN; CREATE DATABASE orders OWNER shop_owner;")
	recipe.SQL(l, source, "orders", `SET ROLE shop_owner;
CREATE TABLE orders (id serial PRIMARY KEY, item text NOT NULL, placed timestamptz NOT NULL DEFAULT now());
INSERT INTO orders (item) SELECT 'item ' || g FROM generate_series(1, 500) g;`)
	if parallel {
		// A single parallel pass can install the parent trigger before a worker finishes COPY into a partition.
		recipe.SQL(l, source, "orders", `SET ROLE shop_owner;
CREATE TABLE p (i int) PARTITION BY LIST (i);
CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1);
CREATE TABLE p2 PARTITION OF p FOR VALUES IN (2);
CREATE TABLE p3 PARTITION OF p FOR VALUES IN (3);
INSERT INTO p SELECT 1 FROM generate_series(1,100000);
INSERT INTO p SELECT 2 FROM generate_series(1,100000);
INSERT INTO p VALUES (3);
CREATE FUNCTION reject_insert() RETURNS trigger LANGUAGE plpgsql
AS $$ BEGIN RAISE EXCEPTION 'trigger fired'; END $$;
CREATE TRIGGER t BEFORE INSERT ON p FOR EACH ROW EXECUTE FUNCTION reject_insert();`)
	}
	catalog := replaytest.Catalog(t, objs, "region-a-cluster", "shop", "orders", "postgres-logical-v2", nil)
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: l.Dir, Worker: l.Worker, Engine: l.Engine, Network: l.Network, Out: replaytest.Writer{T: t}, Err: replaytest.Writer{T: t},
		Current:  replaytest.Declarations(t, objs),
		Bindings: map[string]map[string]string{"sourceReader": {"host": source, "port": "5432", "dbname": "orders", "username": "postgres", "password": password, "sslmode": "disable"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	rp := replaytest.NewRepo(t)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "orders"}
	rp.Seal(t, ds, "20261130t040000z", catalog, captured)
	restored := t.TempDir()
	point := rp.Restore(t, ds, restored)
	decls := replaytest.WriteDeclarations(t, restored, objs)
	work := t.TempDir()

	// into the target profile's recovery service, started from its frozen runtime on a network without a way out
	code, out := rp.Offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.Worker, "--engine", filepath.Base(l.Engine.Program))
	t.Log(out)
	if code != 0 {
		t.Fatalf("replay: exit %d", code)
	}
	report := replaytest.ReadReport(t, out)
	if report.Outcome != replay.Succeeded || report.Target != "services" || replaytest.Phases(report)["restore"] != restoreSteps || replaytest.Phases(report)["verify"] != 8 || report.Kept {
		t.Fatalf("report: %+v", report)
	}
	if entries, _ := os.ReadDir(filepath.Join(report.Directory, "point")); len(entries) != 0 {
		t.Fatal("the replay left the point's plaintext behind")
	}

	// Restore and verify the selected database even when the binding defaults to postgres.
	empty := recipe.Postgres(l, image, password)
	recipe.SQL(l, empty, "postgres", "CREATE DATABASE restored;")
	conn := map[string]string{"host": empty, "port": "5432", "dbname": "postgres", "username": "postgres", "password": password, "sslmode": "disable"}
	keys := replaytest.WriteKeys(t, work, "target.env", conn)
	code, out = rp.Offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.Worker, "--engine", filepath.Base(l.Engine.Program),
		"--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", l.Network)
	t.Log(out)
	if code != 0 {
		t.Fatalf("replay into the existing server: exit %d", code)
	}
	if report := replaytest.ReadReport(t, out); report.Outcome != replay.Succeeded || report.Target != "existing" || len(report.Services) != 0 {
		t.Fatalf("report: %+v", report)
	}
	if got := recipe.SQL(l, empty, "restored", "SELECT count(*) FROM orders;"); got != "500" {
		t.Fatalf("the existing server holds %s orders", got)
	}

	if parallel {
		if got := recipe.SQL(l, empty, "restored", "SELECT count(*), (SELECT count(*) FROM pg_trigger WHERE tgrelid='p'::regclass AND tgname='t' AND tgenabled='O') FROM p;"); got != "200001|1" {
			t.Fatalf("rows and enabled parent triggers: %s", got)
		}
	}

	// a point whose restore fails is the report's outcome, and the command's exit code
	recipe.SQL(l, empty, "restored", "DROP TABLE orders; CREATE TABLE inventory (id int); INSERT INTO inventory VALUES (7); ALTER DATABASE restored OWNER TO postgres;")
	code, out = rp.Offline(t, "replay", point, "--in", work, "--catalog", decls, "--worker", l.Worker, "--engine", filepath.Base(l.Engine.Program),
		"--bind", "targetWriter="+keys, "--bind", "targetReader="+keys, "--value", "database=restored", "--network", l.Network)
	if report := replaytest.ReadReport(t, out); code != 1 || report.Outcome != replay.Failed || !strings.Contains(out, "select an empty database") {
		t.Fatalf("a restore into a database that is not empty: exit %d, %+v", code, report)
	}
	if got := recipe.SQL(l, empty, "restored", "SELECT id, to_regclass('orders') IS NULL, pg_get_userbyid(datdba) FROM inventory, pg_database WHERE datname=current_database();"); got != "7|t|postgres" {
		t.Fatalf("refused restore changed the occupied database: %s", got)
	}
}
