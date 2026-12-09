package postgres_test

// The PostgreSQL cluster-loss exercise against a local kind lab (YOINK_KIND_LAB=1).

import (
	"crypto/rand"
	"encoding/pem"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

func drillCommand(t *testing.T, dir, program string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), program, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", program, args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPostgresClusterLoss(t *testing.T) {
	if os.Getenv("YOINK_KIND_LAB") != "1" {
		t.Skip("set YOINK_KIND_LAB=1 and YOINK_PROCEDURE_IMAGES=1 for the local cluster-loss exercise")
	}
	l := replaytest.NewLab(t)
	kit := l.Dir
	decl := recipe.Objects(t, "postgres")
	declFile := replaytest.WriteDeclarations(t, kit, decl)
	image := recipe.Image(t, decl, "postgres-17-server")
	provider := filepath.Base(l.Engine.Program)
	if l.Engine.Podman {
		provider = "podman"
	}
	source, deleteCluster := startDrillSource(l, image, provider)
	ds := repository.DataSet{Cluster: "region-a-cluster", Namespace: "shop", Name: "orders"}
	catalog := replaytest.Catalog(t, decl, "region-a-cluster", "shop", ds.Name, "postgres-logical-v2", nil)
	captureDir := t.TempDir()
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Current: replaytest.Declarations(t, decl), Parent: captureDir,
		Worker: l.Worker, Engine: l.Engine, Network: l.Network, Out: replaytest.Writer{T: t}, Err: replaytest.Writer{T: t},
		Bindings: map[string]map[string]string{"sourceReader": source},
	})
	if err != nil {
		t.Fatal(err)
	}
	escrow, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(kit, "escrow.key")
	if err := os.WriteFile(identity, []byte(escrow.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	endpoint, restoreKey, run, losePrimary := copyDrillPoint(t, kit, ds, catalog, captured, escrow.Recipient().String())

	start := time.Now()
	losePrimary()
	deleteCluster()
	if err := os.RemoveAll(captureDir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", filepath.Join(kit, "no-cluster"))
	targetPassword := rand.Text()
	target := recipe.Postgres(l, image, targetPassword)
	recipe.SQL(l, target, "postgres", "CREATE DATABASE restored")
	binding := replaytest.WriteKeys(t, kit, "target.env", map[string]string{"host": target, "port": "5432", "dbname": "restored", "username": "postgres", "password": targetPassword, "sslmode": "disable"})
	if os.Getenv("YOINK_DRILL_HANDOFF") == "1" {
		replaytest.WriteKeys(t, kit, "lab.env", map[string]string{"AWS_ACCESS_KEY_ID": "restore", "AWS_SECRET_ACCESS_KEY": restoreKey, "ENDPOINT": endpoint, "ENGINE": provider, "NETWORK": l.Network, "TARGET": target})
		t.Logf("Cluster and primary lost. Follow docs/how-to/run-the-cluster-loss-exercise.md#hand-the-recovery-to-another-operator with KIT=%s", kit)
		deadline := time.Now().Add(20 * time.Minute)
		for {
			_, err := os.Stat(filepath.Join(kit, "complete"))
			if err == nil {
				break
			}
			if !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatal("operator did not finish within 20 minutes")
			}
			time.Sleep(time.Second)
		}
	} else {
		work := t.TempDir()
		t.Setenv("SSL_CERT_FILE", filepath.Join(kit, "store-ca.pem"))
		t.Setenv("AWS_ACCESS_KEY_ID", "restore")
		t.Setenv("AWS_SECRET_ACCESS_KEY", restoreKey)
		drillCommand(t, work, l.Worker, "--offline", "restore", "shop/orders", "--bucket", "region-b/b-r30", "--object-bucket", "region-b/b-r60", "--s3-path-style", "--region-endpoint", "region-b="+endpoint, "--identity", identity, "--to", work)
		points, err := filepath.Glob(filepath.Join(work, "*.tar"))
		if err != nil || len(points) != 1 {
			t.Fatalf("recovered point: %v, %v", points, err)
		}
		drillCommand(t, work, l.Worker, "--offline", "replay", points[0], "--in", ".", "--catalog", declFile, "--worker", l.Worker, "--engine", provider, "--network", l.Network, "--bind", "targetWriter="+binding, "--bind", "targetReader="+binding, "--value", "database=restored")
	}
	got := recipe.SQL(l, target, "restored", "SELECT id, cents FROM orders ORDER BY id")
	if got != "1|125\n2|375" {
		t.Fatalf("recovered ledger rows: %q", got)
	}
	t.Logf("point %s: recovered both committed rows and excluded the rolled-back order in %s from loss", run, time.Since(start).Round(time.Second))
}

// startDrillSource runs PostgreSQL in a uniquely named kind cluster. Only its node
// joins the capture network so the procedure can read the pod through its Service.
func startDrillSource(l *replaytest.Lab, image, provider string) (map[string]string, func()) {
	t, kit := l.T, l.Dir
	t.Helper()
	cluster := "yoink-loss-" + strings.ToLower(rand.Text()[:10])
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "kubeconfig"))
	t.Setenv("KIND_EXPERIMENTAL_PROVIDER", provider)
	node := strings.TrimSpace(string(recipe.Read(t, "../../tests/lab/kind-node.txt")))
	mirror := os.Getenv("DOCKER_HUB_MIRROR")
	if mirror == "" {
		mirror = "docker.io"
	}
	removed := false
	t.Cleanup(func() {
		if !removed {
			if out, err := exec.Command("kind", "delete", "cluster", "--name", cluster).CombinedOutput(); err != nil {
				t.Errorf("clean up %s: %v: %s", cluster, err, out)
			}
		}
	})
	drillCommand(t, kit, "kind", "create", "cluster", "--name", cluster, "--image", mirror+"/"+node, "--wait", "180s")
	drillCommand(t, kit, "kubectl", "--context", "kind-"+cluster, "create", "namespace", "shop")
	kube := func(args ...string) string {
		return drillCommand(t, kit, "kubectl", append([]string{"--context", "kind-" + cluster, "-n", "shop"}, args...)...)
	}
	password := rand.Text()
	kube("run", "orders", "--image="+image, "--env=POSTGRES_PASSWORD="+password, "--env=POSTGRES_DB=orders",
		"--overrides", `{"spec":{"containers":[{"name":"orders","readinessProbe":{"exec":{"command":["pg_isready","-h","127.0.0.1","-U","postgres"]},"periodSeconds":2}}]}}`, "--override-type=strategic")
	kube("wait", "--for=condition=Ready", "pod/orders", "--timeout=240s")
	kube("exec", "orders", "--", "psql", "-X", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "orders", "-c",
		"CREATE TABLE orders (id integer PRIMARY KEY, cents integer NOT NULL); BEGIN; INSERT INTO orders VALUES (1, 125), (2, 375); COMMIT; BEGIN; INSERT INTO orders VALUES (3, 900); ROLLBACK;")
	kube("expose", "pod", "orders", "--port=5432", "--type=NodePort")
	port := kube("get", "svc", "orders", "-o", "jsonpath={.spec.ports[0].nodePort}")
	host := cluster + "-control-plane"
	l.Do("network", "connect", l.Network, host)

	return map[string]string{"host": host, "port": port, "dbname": "orders", "username": "postgres", "password": password, "sslmode": "disable"}, func() {
		drillCommand(t, kit, "kind", "delete", "cluster", "--name", cluster)
		removed = true
	}
}

// copyDrillPoint seals to one site as the platform's seal Job does and runs the copier against two independent
// servers. The offline client gets the second site's TLS endpoint and read key, and the point's run.
func copyDrillPoint(t *testing.T, kit string, ds repository.DataSet, catalog []byte, captured replay.Captured, recipient string) (endpoint, restoreKey, run string, losePrimary func()) {
	t.Helper()
	sites := map[string]*s3test.Server{}
	spec := placementtest.Pair()
	pair := spec.Plans["pair"]
	pair.Tiers = []string{"standard"}
	spec.Plans["pair"] = pair
	spec.Options.DefaultTier = "standard"
	for site, classes := range spec.Sites {
		srv := s3test.New(map[string]string{"copier": rand.Text(), "restore": rand.Text(), replaytest.WriterKey: rand.Text()})
		t.Cleanup(srv.Close)
		sites[site] = srv
		for _, class := range classes {
			srv.AddBucket(class.Bucket, site, class.Days, map[string][]string{
				"copier":             {s3test.Put, s3test.Get, s3test.List, s3test.GetVersion},
				"restore":            {s3test.Get, s3test.List, s3test.GetVersion, s3test.ListVersions},
				replaytest.WriterKey: {s3test.Put, s3test.Get, s3test.List, s3test.GetVersion},
			})
		}
	}
	primary := sites["region-a"]
	run = replaytest.SealAsWorker(t, primary, replaytest.Repository{Region: "region-a", Backups: "a-r30", Objects: "a-r60", Records: "a-r730"},
		ds, catalog, captured, recipient)
	c := copier.Copier{Platform: config.Platform{Cluster: ds.Cluster}, Placement: placementtest.Read(t, spec), Log: slog.Default(), Store: func(site string, st placement.Store) (store.Store, error) {
		return sites[site].Client(st.Region, "copier").Bucket(st.Bucket), nil
	}}
	res, err := c.Once(t.Context())
	if err != nil || res.Copied != 1 {
		t.Fatalf("copy point: %+v, %v", res, err)
	}
	secondary := httptest.NewTLSServer(sites["region-b"].Config.Handler)
	t.Cleanup(secondary.Close)
	replaytest.WriteFile(t, kit, "store-ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: secondary.Certificate().Raw})))

	return secondary.URL, sites["region-b"].Secrets["restore"], run, primary.Close
}
