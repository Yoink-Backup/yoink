package worker_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// The gateway tests write object sets into the object store a restore target of the shipped object-set definitions
// runs (procedures/object-sets/values.yaml: versitygw's POSIX gateway, its upstream image by digest), configured as the
// recovery service private-s3 configures it: a restore test's sample and a restore's whole set, both read back through
// the store's own S3 API. They run only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names
// another docker-compatible CLI, such as podman.

// gatewayPartSize is the broker's part size in the gateway tests: an S3 store takes no smaller part of a multipart
// write but the last.
const gatewayPartSize = 5 << 20

// gatewayObjects are a set with every form of key and object a sample carries, in parts the store takes.
func gatewayObjects() []sourceObject {
	objects := []sourceObject{
		{key: "@scope/package/-/package-1.0.0.tgz", body: "tarball", headers: map[string]string{"Content-Type": "application/gzip"}},
		{key: "v2/library%2Fredis/manifests/sha256%3Aabc", body: `{"schemaVersion":2}`},
		{key: "files/with space+plus.txt", body: "spaced"},
		{key: "files/ünïcödé.bin", body: "unicode"},
		{key: "layers/big.bin", body: strings.Repeat("0123456789", gatewayPartSize/10+100_000),
			headers: map[string]string{"Content-Type": "application/octet-stream", "X-Amz-Meta-Digest": "sha256:abc"}},
		{key: "typed.json", body: `{"a":1}`, headers: map[string]string{"Content-Type": "application/json", "Cache-Control": "no-cache", "X-Amz-Meta-Origin": "build 7"}},
		{key: "empty.marker", body: ""},
	}
	for _, k := range []string{"plain/a.bin", "plain/b.bin", "plain/c.bin", "plain/d.bin"} {
		objects = append(objects, sourceObject{key: k, body: strings.Repeat(k, 50)})
	}
	return objects
}

// gateway starts the object store of the recovery service private-s3 and returns a bucket of it as a target.
func gateway(t *testing.T) *worker.BucketSource {
	t.Helper()
	if os.Getenv("YOINK_PROCEDURE_IMAGES") != "1" {
		t.Skip("set YOINK_PROCEDURE_IMAGES=1 to write into the shipped recovery service's object store")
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
			SharedRecoveryServices map[string]struct {
				Port int               `json:"port"`
				Env  map[string]string `json:"env"`
			} `json:"sharedRecoveryServices"`
		} `json:"procedureCatalog"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	image := values.ProcedureCatalog.SharedRuntimes["object-store-server"].Image
	service := values.ProcedureCatalog.SharedRecoveryServices["private-s3"]
	name := "yoink-gateway-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	args := []string{"run", "-d", "--rm", "--name", name, "--read-only", "--tmpfs", "/data", "--tmpfs", "/tmp", "--user", "65532:65532",
		"-p", "127.0.0.1::" + strings.TrimPrefix(service.Env["VGW_PORT"], ":")}
	for k, v := range service.Env {
		v = strings.NewReplacer("$(credentials.accessKey)", "restore-access", "$(credentials.secretKey)", "restore-secret").Replace(v)
		args = append(args, "-e", k+"="+v)
	}
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		cmd := exec.Command(cmp.Or(os.Getenv("DOCKER"), "docker"), args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}
	run(append(args, image.Sources[0].Registry+"@"+image.Digest)...)
	t.Cleanup(func() { _ = exec.Command(cmp.Or(os.Getenv("DOCKER"), "docker"), "rm", "-f", name).Run() })
	address := run("port", name, strings.TrimPrefix(service.Env["VGW_PORT"], ":"))
	endpoint := "http://" + strings.Fields(address)[0]
	for deadline := time.Now().Add(time.Minute); ; {
		if resp, err := http.Get(endpoint + service.Env["VGW_HEALTH"]); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the gateway did not become ready")
		}
		time.Sleep(200 * time.Millisecond)
	}
	return &worker.BucketSource{Endpoint: endpoint, Region: service.Env["VGW_REGION"], Bucket: "restore", AccessKey: "restore-access", SecretKey: "restore-secret"}
}

// stored reads every object of the gateway's bucket back through its S3 API: its bytes' SHA-256 and its metadata.
func stored(t *testing.T, target *worker.BucketSource) map[string]repository.BucketObject {
	t.Helper()
	endpoint := strings.TrimSuffix(target.Endpoint, "/")
	c := s3.New(target.Region, func(bucket string) string { return endpoint + "/" + bucket }, store.Credentials{AccessKey: target.AccessKey, SecretKey: target.SecretKey})
	listed, err := c.List(context.Background(), target.Bucket, "")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]repository.BucketObject{}
	for _, l := range listed {
		body, h, err := c.OpenVersionHeaders(context.Background(), target.Bucket, l.Key, "")
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.New()
		n, err := io.Copy(sum, body)
		body.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[l.Key] = repository.BucketObject{Key: l.Key, Size: n, SHA256: hex.EncodeToString(sum.Sum(nil)), Metadata: s3.Metadata(h)}
	}
	return out
}

// sameObject says whether the gateway holds an object of the set as captured: its bytes and the metadata it was
// written with.
func sameObject(t *testing.T, want repository.BucketObject, got repository.BucketObject) {
	t.Helper()
	if got.Size != want.Size || got.SHA256 != want.SHA256 {
		t.Errorf("%q: %d bytes %s, want %d bytes %s", want.Key, got.Size, got.SHA256, want.Size, want.SHA256)
	}
	for name, value := range want.Metadata {
		if got.Metadata[name] != value {
			t.Errorf("%q: %s %q, want %q", want.Key, name, got.Metadata[name], value)
		}
	}
}

func TestARestoreTestWritesItsSampleIntoTheRecoveryServicesObjectStore(t *testing.T) {
	target := gateway(t)
	m := fetchObjectsInParts(t, gatewayObjects(), gatewayPartSize)
	index := m.index(t).Objects
	written := filepath.Join(t.TempDir(), "written.json")
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target,
		Inventory: filepath.Join(m.dir, "objects.json"), Sample: &worker.Sample{MaxObjects: 1, MaxBytes: 1 << 10}, Written: written})
	if err != nil {
		t.Fatal(err)
	}
	if done.Verified != len(index) || done.Written >= len(index) {
		t.Fatalf("a sample of a checked set: %+v of %d", done, len(index))
	}
	got := stored(t, target)
	if len(got) != done.Written {
		t.Fatalf("the store holds %d objects, the step wrote %d", len(got), done.Written)
	}
	for _, o := range index {
		if g, ok := got[o.Key]; ok {
			sameObject(t, o, g)
		}
	}
	for _, key := range []string{"@scope/package/-/package-1.0.0.tgz", "v2/library%2Fredis/manifests/sha256%3Aabc", "files/with space+plus.txt",
		"files/ünïcödé.bin", "layers/big.bin", "typed.json", "empty.marker"} {
		if _, ok := got[key]; !ok {
			t.Errorf("the sample lacks %q", key)
		}
	}
	raw, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Objects []inventoryEntry `json:"objects"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil || len(listed.Objects) != len(got) {
		t.Fatalf("the written inventory lists %d objects, the store holds %d: %v", len(listed.Objects), len(got), err)
	}
}

func TestARestoreWritesTheWholeSetStraightIntoAnObjectStore(t *testing.T) {
	target := gateway(t)
	m := fetchObjectsInParts(t, gatewayObjects(), gatewayPartSize)
	index := m.index(t).Objects
	if i := slices.IndexFunc(index, func(o repository.BucketObject) bool { return o.Key == "layers/big.bin" }); i < 0 || len(index[i].Parts) < 2 {
		t.Fatal("the set holds no object of several parts")
	}
	done, err := m.job.Materialize(context.Background(), worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target,
		Inventory: filepath.Join(m.dir, "objects.json")})
	if err != nil {
		t.Fatal(err)
	}
	got := stored(t, target)
	if done.Written != len(index) || len(got) != len(index) {
		t.Fatalf("the whole set: wrote %d, the store holds %d of %d", done.Written, len(got), len(index))
	}
	for _, o := range index {
		sameObject(t, o, got[o.Key])
	}
}

func TestAnIntoWritesTheWholeSetIntoAnExistingEmptyBucketOfAnObjectStore(t *testing.T) {
	target := gateway(t)
	endpoint := strings.TrimSuffix(target.Endpoint, "/")
	c := s3.New(target.Region, func(bucket string) string { return endpoint + "/" + bucket }, store.Credentials{AccessKey: target.AccessKey, SecretKey: target.SecretKey})
	if err := c.CreateBucket(context.Background(), target.Bucket); err != nil {
		t.Fatal(err)
	}
	m := fetchObjectsInParts(t, gatewayObjects(), gatewayPartSize)
	index := m.index(t).Objects
	in := worker.MaterializeInput{Point: m.point, Artifact: "blobs", Indexes: m.out, Target: target, ExistingEmpty: true, Inventory: filepath.Join(m.dir, "objects.json")}
	if _, err := m.job.Materialize(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	got := stored(t, target)
	if len(got) != len(index) {
		t.Fatalf("the store holds %d of %d", len(got), len(index))
	}
	for _, o := range index {
		sameObject(t, o, got[o.Key])
	}
	if _, err := m.job.Materialize(context.Background(), in); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("a bucket that holds objects already: %v", err)
	}
}
