package replay

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

type bucketWriterProbe struct {
	Engine
	container Container
	request   bucketWrite
}

func (p *bucketWriterProbe) Run(_ context.Context, c Container, stdin io.Reader, _, _ io.Writer) (int, error) {
	p.container = c
	return 0, json.NewDecoder(stdin).Decode(&p.request)
}

func TestMaterializeBucketJoinsTheTargetsPrivateNetwork(t *testing.T) {
	probe := &bucketWriterProbe{}
	r := run{network: "private-network", report: &Report{Target: "services", Services: []ServiceReport{{Name: "store", Image: "store-image"}}},
		o: Options{Worker: "/worker", ObjectSets: t.TempDir(), Engine: probe, StepTimeout: time.Minute}}
	if err := json.Unmarshal([]byte(`{"bindings":{"writer":{"from":"store.output","configRef":"s3"}}}`), &r.profile); err != nil {
		t.Fatal(err)
	}
	dest := target{network: r.network, bindings: map[string]map[string]string{"writer": {"endpoint": "http://target-store", "region": "local", "bucket": "restored", "access-key-id": "user", "secret-access-key": "test"}}}
	objects := []repository.BucketObject{{Key: "key"}}
	if err := r.materializeBucket(t.Context(), "restore-1", dest, "writer", "set", objects, []bool{true}); err != nil {
		t.Fatal(err)
	}
	c := probe.container
	if c.Network != r.network || c.Image != "store-image" || len(c.Args) != 1 || c.Args[0] != "replay-write-bucket" || c.Security == nil || len(c.Mounts) != 2 || !c.Mounts[1].ReadOnly || c.Mounts[1].Source != filepath.Join(r.o.ObjectSets, "set") || probe.request.Target.Bucket != "restored" || !probe.request.Selected[0] {
		t.Fatalf("incorrect writer container or request")
	}
	dest.network = "other-network"
	if err := r.materializeBucket(t.Context(), "restore-1", dest, "writer", "set", objects, []bool{true}); err == nil {
		t.Fatal("accepted a different network")
	}
}
