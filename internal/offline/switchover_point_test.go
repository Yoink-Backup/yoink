package offline_test

import (
	"context"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A data step names its points by ID: the newest complete point of the source's data set in its repositories, or the
// point of a run, read with the reader's credential.
func TestPointIDNamesTheNewestPointOrARunsPoint(t *testing.T) {
	f := setup(t)
	stores := withStores([]string{"--bucket", "region-a/repo-region-a"})
	for run, want := range map[string]string{"": "20261124t040000z", "20261123t040000z": "20261123t040000z"} {
		got, err := f.env.PointID(context.Background(), stores, ds.Cluster, ds.Namespace+"/"+ds.Name, run)
		if err != nil {
			t.Fatal(err)
		}
		key, _ := ds.ObjectKey(want, repository.ManifestName)
		manifest, err := f.srv.Client("region-a", "writer").Get(context.Background(), "repo-region-a", key, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if got != repository.PointID(manifest) {
			t.Fatalf("run %q: %s, want the point of %s", run, got, want)
		}
	}
	if _, err := f.env.PointID(context.Background(), stores, ds.Cluster, "web-app/absent", ""); err == nil {
		t.Fatal("a data set without points has a point")
	}
}

// A data step looks its points up on the workstation with the workstation's own credential from the environment, as
// the run's other reads there do: the reader binding is the import's, which the store may admit only from the target
// cluster. Without a credential in the environment the lookup takes the reader binding.
func TestADataStepLooksItsPointUpWithTheWorkstationsCredential(t *testing.T) {
	f := setup(t)
	stores := withStores([]string{"--bucket", "region-a/repo-region-a"})
	steps := &offline.SwitchoverSteps{Env: f.env, Stores: stores}
	// a reader key the store refuses from here
	refused := map[string]string{"access_key": "cluster-only", "secret_key": "elsewhere"}
	if _, err := steps.DataPointID(context.Background(), ds.Cluster, ds.Namespace+"/"+ds.Name, "", refused); err != nil {
		t.Fatalf("the lookup with the environment's credential: %v", err)
	}
	getenv := f.env.Getenv
	f.env.Getenv = func(k string) string {
		if k == "AWS_ACCESS_KEY_ID" || k == "AWS_SECRET_ACCESS_KEY" {
			return ""
		}
		return getenv(k)
	}
	reader := map[string]string{"access_key": "restore", "secret_key": "one-day"}
	if _, err := steps.DataPointID(context.Background(), ds.Cluster, ds.Namespace+"/"+ds.Name, "", reader); err != nil {
		t.Fatalf("the lookup without a credential in the environment, with the reader binding: %v", err)
	}
	if _, err := steps.DataPointID(context.Background(), ds.Cluster, ds.Namespace+"/"+ds.Name, "", refused); err == nil {
		t.Fatal("a refused reader binding found the point")
	}
}
