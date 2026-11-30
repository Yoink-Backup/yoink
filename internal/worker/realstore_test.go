package worker_test

import (
	"bytes"
	"cmp"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// The real store tests seal and fetch points against an S3 object store with versioning and compliance locks
// instead of the fake one: versitygw's POSIX gateway (the image of the shipped object-set definitions, by digest)
// with its versioning directory, its buckets made locked by the AWS command line's upstream image. They run only with
// YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such as podman.

// awsCLI is the AWS command line's upstream image (amazon/aws-cli 2.27.50), which makes the locked buckets.
const awsCLI = "docker.io/amazon/aws-cli@sha256:48c3d4212e2f5b0e24bdc6af7708f9412ce65425a79575e0f78b8f8c0dcd70ab"

// realStore starts the gateway with the writer's key as its root, makes the platform's buckets in it, versioned and
// locked in compliance mode by default, and points the broker at it.
func realStore(t *testing.T, p *platform) {
	t.Helper()
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to seal into a real object store")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "procedures", "object-sets", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		ProcedureCatalog struct {
			SharedRuntimes map[string]struct {
				Image struct {
					Digest  string `json:"digest"`
					Sources []struct {
						Registry string `json:"registry"`
					} `json:"sources"`
				} `json:"image"`
			} `json:"sharedRuntimes"`
		} `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	image := values.ProcedureCatalog.SharedRuntimes["object-store-server"].Image
	docker := cmp.Or(os.Getenv("DOCKER"), "docker")
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(docker, args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	name := "yoink-store-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	run("run", "-d", "--rm", "--name", name, "--read-only", "--tmpfs", "/data", "--tmpfs", "/versions", "--tmpfs", "/tmp", "--user", "65532:65532",
		"-p", "127.0.0.1::7070", "-e", "ROOT_ACCESS_KEY=writer", "-e", "ROOT_SECRET_KEY=w", "-e", "VGW_BACKEND=posix", "-e", "VGW_BACKEND_ARG=/data",
		"-e", "VGW_VERSIONING_DIR=/versions", "-e", "VGW_PORT=:7070", "-e", "VGW_HEALTH=/health", "-e", "VGW_REGION=region-a", image.Sources[0].Registry+"@"+image.Digest)
	t.Cleanup(func() { _ = exec.Command(docker, "rm", "-f", name).Run() })
	endpoint := "http://" + strings.Fields(run("port", name, "7070"))[0]
	for deadline := time.Now().Add(time.Minute); ; {
		if resp, err := http.Get(endpoint + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the object store did not become ready")
		}
		time.Sleep(200 * time.Millisecond)
	}
	aws := func(args ...string) {
		t.Helper()
		run(append([]string{"run", "--rm", "--network", "host", "-e", "AWS_ACCESS_KEY_ID=writer", "-e", "AWS_SECRET_ACCESS_KEY=w",
			"-e", "AWS_DEFAULT_REGION=region-a", awsCLI, "--endpoint-url", endpoint, "s3api"}, args...)...)
	}
	for bucket, days := range map[string]string{siteABackups: "30", siteARecords: "730", siteAObjects: "60"} {
		aws("create-bucket", "--bucket", bucket, "--object-lock-enabled-for-bucket", "--create-bucket-configuration", "LocationConstraint=region-a")
		aws("put-object-lock-configuration", "--bucket", bucket, "--object-lock-configuration",
			`{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Days":`+days+`}}}`)
	}
	p.server.Open = func(bucket string, creds store.Credentials) (store.Store, error) {
		return s3.New("region-a", func(bucket string) string { return endpoint + "/" + bucket }, creds).Bucket(bucket), nil
	}
}

func TestChunksSealIntoARealObjectStoreAndFetchBackFromIt(t *testing.T) {
	p, point := sealPlatform(t)
	realStore(t, p)
	p.server.Now = runClock()
	dump := dumpLike(7, 6<<20)
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dump, 0o600); err != nil {
		t.Fatal(err)
	}
	seal := func() (worker.Sealed, *repository.Manifest) {
		t.Helper()
		job := p.job(t, "web-app-seal")
		job.HTTP = &http.Client{}
		sealed, err := job.Seal(context.Background(), worker.SealInput{Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1}`)})
		if err != nil {
			t.Fatal(err)
		}
		d := repository.DataSet{Cluster: "steel", Namespace: "web-app", Name: "orders"}
		dir, _ := d.BackupDir(sealed.Run)
		c, err := p.server.Open(siteABackups, store.Credentials{AccessKey: "writer", SecretKey: "w"})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := c.Get(context.Background(), dir+repository.ManifestName, "", "", repository.MaxManifest)
		if err != nil {
			t.Fatal(err)
		}
		m, err := repository.ReadManifest(raw)
		if err != nil {
			t.Fatal(err)
		}
		return sealed, m
	}
	_, first := seal()
	_, second := seal()
	if first.Checks["chunksStored"] == "0" || second.Checks["chunksStored"] != "0" {
		t.Fatalf("the second seal of the same files stored chunks: %v, %v", first.Checks, second.Checks)
	}
	dump[3<<20] ^= 0xff
	if err := os.WriteFile(filepath.Join(point, "database.dump"), dump, 0o600); err != nil {
		t.Fatal(err)
	}
	third, m := seal()
	if m.Checks["chunksStored"] != "1" && m.Checks["chunksStored"] != "2" {
		t.Fatalf("one changed byte stored %s chunks", m.Checks["chunksStored"])
	}
	p.server.Reviewer = reviewer{"web-app-fetch": "web-app/yoink-fetch"}
	p.server.Fetchable = restorable{"web-app/orders/" + third.Point: true}
	job := p.job(t, "web-app-fetch")
	job.HTTP = &http.Client{}
	dir := t.TempDir()
	if _, err := job.Fetch(context.Background(), worker.FetchInput{Point: third.Point, Dir: dir, Out: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "database.dump")); !bytes.Equal(got, dump) {
		t.Fatal("the fetch from the real store did not reassemble the file")
	}
}

// A chained data set's first point, which starts where its capture says, and the next one, which continues it, seal into
// a real object store, and the broker reads their chain back from it: the next capture starts at the second's end.
func TestAChainedDataSetsPointsSealIntoARealObjectStoreAndTheBrokerReadsTheirChain(t *testing.T) {
	p, point := sealPlatform(t)
	realStore(t, p)
	p.server.Config.Coordinator = "backup/yoink-coordinator"
	p.server.Reviewer = reviewer{"web-app-seal": "web-app/yoink-seal", "coordinator": "backup/yoink-coordinator"}
	day := time.Now().UTC().Truncate(time.Hour)
	seal := func(at time.Time, from, to string) worker.Sealed {
		t.Helper()
		p.server.Now = func() time.Time { return at }
		job := p.job(t, "web-app-seal")
		job.HTTP = &http.Client{}
		job.Now = func() time.Time { return at }
		sealed, err := job.Seal(context.Background(), worker.SealInput{
			Backup: "orders-20261127t1200z", Point: point, Catalog: []byte(`{"version":1}`),
			Evidence: []procedure.Input{evidenceOf(t, point, "database.dump")}, Chain: &repository.Chain{From: from, To: to},
		})
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	first := seal(day.Add(-2*time.Hour), "2026-11-28T23:59:59Z", "2026-11-30T00:00:00Z")
	second := seal(day.Add(-time.Hour), "2026-11-30T00:00:00Z", "2026-12-01T00:00:00Z")
	p.server.Now = time.Now
	code, answer := chainOf(t, p, "coordinator", "")
	if code != http.StatusOK || answer.Previous == nil || answer.Previous.To != "2026-12-01T00:00:00Z" || answer.Previous.Run != second.Run {
		t.Fatalf("the next capture starts at the second point's end: %d %+v", code, answer)
	}
	code, answer = chainOf(t, p, "coordinator", first.Point)
	if code != http.StatusOK || answer.Point == nil || answer.Point.From != "2026-11-28T23:59:59Z" || answer.Previous != nil {
		t.Fatalf("the first point starts where its capture said, with none before it: %d %+v", code, answer)
	}
}
