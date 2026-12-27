package offline_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3/s3test"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// preserved makes a preservation of the fixture's newest point as the copier does, and then empties the repositories.
func preserved(t *testing.T, f *fixture) {
	t.Helper()
	for bucket, region := range map[string]string{"records-region-a": "region-a", "records-region-b": "region-b", "keep-region-b": "region-b"} {
		f.srv.AddBucket(bucket, region, 3650, map[string][]string{
			"writer": {s3test.Put, s3test.Get, s3test.List}, "restore": {s3test.Get, s3test.List, s3test.ListVersions, s3test.GetVersion},
		})
	}
	spec := placementtest.Two("region-a", "region-b", map[string]placementtest.Stores{
		"r30": {A: "repo-region-a", B: "repo-region-b", Days: 30}, "r60": {A: "objects-region-a", B: "objects-region-b", Days: 60},
		"r730": {A: "records-region-a", B: "records-region-b", Days: 3650},
	})
	spec.Sites["region-b"]["keep"] = placementtest.Store{Bucket: "keep-region-b", Days: 3650}
	pair := spec.Plans["pair"]
	pair.Preservation = []placementtest.Preservation{{Name: "long", Site: "region-b", Class: "keep"}}
	spec.Plans["pair"] = pair
	key, _ := ds.ObjectKey("20261124t040000z", repository.ManifestName)
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(),
		map[schema.GroupVersionResource]string{api.Preservations: "PreservationList"},
		&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/" + api.Version, "kind": "Preservation",
			"metadata": map[string]any{"name": "keep", "namespace": ds.Namespace, "uid": "uid-keep"},
			"spec": map[string]any{"dataSetRef": map[string]any{"name": ds.Name}, "point": repository.PointID(f.srv.Object("repo-region-a", key).Body),
				"class": "long", "reason": "incident 7", "requestedBy": "alice"},
		}})
	c := &copier.Copier{Platform: config.Platform{Cluster: ds.Cluster}, Placement: placementtest.Read(t, spec), API: client,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: f.srv.Now,
		Store: func(_ string, st placement.Store) (store.Store, error) {
			return f.srv.Client(st.Region, "writer").Bucket(st.Bucket), nil
		}}
	if _, err := c.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	made, err := client.Resource(api.Preservations).Namespace(ds.Namespace).Get(context.Background(), "keep", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if phase, _, _ := unstructured.NestedString(made.Object, "status", "phase"); phase != api.PreservationPreserved {
		t.Fatalf("%v", made.Object["status"])
	}
	for _, bucket := range []string{"repo-region-a", "repo-region-b", "objects-region-a", "objects-region-b"} {
		clear(f.srv.Buckets[bucket].Objects)
	}
}

// A preserved point restores from the preservation bucket alone, once every repository has lost it.
func TestAPreservedPointRestoresWithoutTheRepositories(t *testing.T) {
	f := setup(t)
	preserved(t, f)
	for _, cluster := range [][]string{nil, {"--cluster", "steel"}} {
		dir := t.TempDir()
		args := append([]string{"restore", "web-app/web-app-postgresql", "--preserved", "uid-keep", "--bucket", "region-b/keep-region-b", "--to", dir}, cluster...)
		if code := offline.Main(context.Background(), withStores(args), f.env); code != 0 {
			t.Fatalf("exit %d: %s", code, f.errOut)
		}
		written, _ := filepath.Glob(filepath.Join(dir, "*.tar"))
		if len(written) != 1 {
			t.Fatalf("%v", written)
		}
		if got, err := os.ReadFile(written[0]); err != nil || !bytes.Equal(got, f.plain) {
			t.Fatalf("not the backup: %v", err)
		}
	}
	f.out.Reset()
	if code := offline.Main(context.Background(), withStores([]string{"status", "--preservations", "--bucket", "region-b/keep-region-b"}), f.env); code != 0 {
		t.Fatalf("exit %d: %s", code, f.errOut)
	}
	for _, want := range []string{"uid-keep", "web-app/web-app-postgresql", "20261124t040000z", "alice", "incident 7", "yes"} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("no %q in %s", want, f.out)
		}
	}
	if code := offline.Main(context.Background(), withStores([]string{"restore", "web-app/web-app-postgresql", "--preserved", "uid-other", "--bucket", "region-b/keep-region-b", "--verify-only"}), f.env); code == 0 {
		t.Fatal("restored a preservation that does not exist")
	}
}
