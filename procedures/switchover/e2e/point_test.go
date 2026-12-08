package e2e_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/replay"
	"github.com/Yoink-Backup/yoink/internal/replay/replaytest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/procedures/internal/recipe"
)

// clusterStateManifests writes the declarations of the recipe cluster-state, whose points the switchover restores, with
// the binding format it signs in with, and returns their file.
func (l *lab) clusterStateManifests() string {
	return recipe.Manifests(l.t, l.dir, "kubernetes-api", "cluster-state")
}

// clusterStateDataSet is the source's cluster-state data set, in the platform's namespace yoink.
var clusterStateDataSet = repository.DataSet{Cluster: "source", Namespace: "yoink", Name: "cluster-state"}

// repo is the source's backup repository in the object store, and the escrowed key its points are encrypted to.
type repo struct {
	l      *lab
	store  *objectStore
	escrow *age.X25519Identity
	// identity is the escrowed key's file, which the offline commands read.
	identity string
}

func (l *lab) newRepo(o *objectStore) *repo {
	l.t.Helper()
	escrow, err := age.GenerateX25519Identity()
	if err != nil {
		l.t.Fatal(err)
	}
	identity := filepath.Join(l.dir, "escrow")
	if err := os.WriteFile(identity, []byte(escrow.String()), 0o600); err != nil {
		l.t.Fatal(err)
	}
	return &repo{l: l, store: o, escrow: escrow, identity: identity}
}

// capture takes a point of the cluster's state with the cluster-state procedure in its upstream image, as the
// platform's capture does, and seals it into the repository as the run's point.
func (rp *repo) capture(c *cluster, run string) {
	t := rp.l.t
	t.Helper()
	manifests := rp.l.clusterStateManifests()
	objs := replaytest.PlatformDeclarations(t, manifests, clusterStateDataSet.Namespace)
	catalog := replaytest.Catalog(t, objs, clusterStateDataSet.Cluster, clusterStateDataSet.Namespace, clusterStateDataSet.Name, "cluster-state-v1",
		func(p *unstructured.Unstructured) {
			if err := unstructured.SetNestedStringSlice(p.Object, []string{"--server", c.Server}, "spec", "parameters", "server"); err != nil {
				t.Fatal(err)
			}
		})
	raw, err := os.ReadFile(manifests)
	if err != nil {
		t.Fatal(err)
	}
	decls, err := replay.ParseDeclarations(raw, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	captured, err := replay.Capture(t.Context(), replay.CaptureOptions{
		Catalog: catalog, Parent: rp.l.dir, Worker: rp.l.worker, Engine: rp.l.engine, Network: rp.l.network,
		Out: testWriter{t}, Err: testWriter{t}, Current: decls, Bindings: map[string]map[string]string{"clusterReader": c.CaptureKeys},
	})
	if err != nil {
		t.Fatal(err)
	}
	replaytest.Seal(t, clusterStateDataSet, run, catalog, captured, rp.escrow.Recipient().String(), rp.store.put)
}

// offline runs `yoink --offline <args>` as the person at the workstation does, against the object store with a
// reader's key, and returns its exit code and output.
func (rp *repo) offline(args ...string) (int, string) {
	rp.l.t.Helper()
	var out bytes.Buffer
	env := &offline.Env{
		In: strings.NewReader(""), Out: &out, Err: &out, Version: "test", Now: time.Now,
		// the store answers below its base URL, by path; the plan's repository names it by the address the clusters
		// reach it at, which the workstation reaches at the published port
		Open: func(spec backend.Spec, creds store.Credentials) (store.Store, error) {
			return s3.New(spec.Region, func(bucket string) string { return rp.store.Endpoint + "/" + bucket }, creds).Bucket(spec.Bucket), nil
		},
		Secret: func(string) (string, error) { return "", io.EOF },
		Getenv: func(k string) string {
			return map[string]string{"AWS_ACCESS_KEY_ID": rp.store.Key.AccessKey, "AWS_SECRET_ACCESS_KEY": rp.store.Key.SecretKey}[k]
		},
	}
	code := offline.Main(rp.l.t.Context(), args, env)
	return code, out.String()
}

// restore writes the newest cluster-state point with the offline restore and returns the tar's path.
func (rp *repo) restore() string {
	t := rp.l.t
	t.Helper()
	dir := t.TempDir()
	code, out := rp.offline("restore", clusterStateDataSet.Namespace+"/"+clusterStateDataSet.Name, "--cluster", clusterStateDataSet.Cluster,
		"--bucket", "region-a/"+repositoryBucket, "--region-endpoint", "region-a=http://objects:7070", "--to", dir, "--identity", rp.identity)
	if code != 0 {
		t.Fatalf("offline restore: exit %d\n%s", code, out)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "*.tar"))
	if len(matches) != 1 {
		t.Fatalf("the offline restore wrote %v", matches)
	}
	return matches[0]
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
