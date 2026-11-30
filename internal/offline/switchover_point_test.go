package offline_test

import (
	"context"
	"testing"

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
