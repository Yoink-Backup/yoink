// Package crossplane_test runs the switchover actions of the recipe switchover-crossplane in their runtime's upstream Python image against
// a throwaway k3s cluster with a managed resource's definition (actiontest.BucketCRD) and managed resources whose
// status and events the test writes as a provider would: the actions read only those, so no provider runs. It runs
// only with YOINK_PROCEDURE_IMAGES=1 (the pipeline's procedures job); DOCKER names another docker-compatible CLI, such
// as podman. The checks of the recipe itself run always.
package crossplane_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/containertest"
	"github.com/Yoink-Backup/yoink/procedures/switchover/internal/actiontest"
)

func TestTheManifestsEmbedTheScriptsAndDeclareValidActions(t *testing.T) {
	s := actiontest.Load(t, "switchover-crossplane")
	s.Embedded(t, "switchover-crossplane", "../kubernetes/kube.py", "crossplane.py")
	s.Validate(t, "kubernetes-api")
}

const ready = `{"conditions": [{"type": "Synced", "status": "True", "reason": "ReconcileSuccess", "lastTransitionTime": "2026-01-01T00:00:00Z"},
 {"type": "Ready", "status": "True", "reason": "Available", "lastTransitionTime": "2026-01-01T00:00:00Z"}]}`

func bucket(c *actiontest.Cluster, name, external string) {
	c.Apply(`{"apiVersion": "example.org/v1", "kind": "Bucket", "metadata": {"name": "` + name + `", "labels": {"wave": "stores"},
	 "annotations": {"crossplane.io/external-name": "` + external + `"}}, "spec": {"forProvider": {"region": "region-a"}}}`)
}

func TestTheActionsReadManagedResources(t *testing.T) {
	actiontest.Images(t)
	p := containertest.New(t)
	network := p.Network(false)
	cluster := actiontest.Kubernetes(t, p, network)
	cluster.Apply(actiontest.BucketCRD)
	cluster.Kubectl("", "wait", "--for", "condition=Established", "crd/buckets.example.org")
	r := actiontest.NewRunner(t, p, actiontest.Load(t, "switchover-crossplane"), network)
	api := map[string]string{"api": cluster.Binding}
	bucket(cluster, "data", "bucket-123")
	bucket(cluster, "logs", "bucket-456")
	cluster.SetStatus("buckets.example.org", "", "data", ready, true)

	res := r.Must(t, 1, "crossplane-await-ready", "check", map[string]any{"selector": "wave=stores"}, api)
	if !strings.Contains(res.Stdout, `"example.org/Bucket logs": "not Synced"`) {
		t.Fatalf("the summary does not name the bucket that is not ready: %s", res.Stdout)
	}
	cluster.SetStatus("buckets.example.org", "", "logs", ready, true)
	r.Must(t, 0, "crossplane-await-ready", "run", map[string]any{"resources": []string{"example.org/buckets"}, "timeout": "30s"}, api)

	r.Must(t, 0, "crossplane-external-names", "run", nil, api)
	names, err := os.ReadFile(filepath.Join(r.Work, "out", "external-names.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(names), `"example.org/Bucket data": "bucket-123"`) {
		t.Fatalf("external names: %s", names)
	}
	expected := map[string]any{"expected": string(names)}
	r.Must(t, 0, "crossplane-observe-check", "run", expected, api)

	// a provider that started to create, created, or bound another name: each fails the gate
	cluster.Kubectl("", "annotate", "bucket", "logs", "crossplane.io/external-create-pending=2026-01-01T00:00:00Z")
	cluster.Apply(`{"apiVersion": "v1", "kind": "Event", "metadata": {"name": "data.created", "namespace": "default"},
	 "involvedObject": {"apiVersion": "example.org/v1", "kind": "Bucket", "name": "data"}, "reason": "CreatedExternalResource",
	 "message": "Successfully requested creation of external resource", "type": "Normal", "source": {"component": "provider"}}`)
	bucket(cluster, "new", "bucket-789")
	res = r.Must(t, 1, "crossplane-observe-check", "check", expected, api)
	problems, _ := res.Summary["problems"].(map[string]any)
	if len(problems) != 3 || problems["example.org/Bucket logs"] == nil || problems["example.org/Bucket data"] == nil || problems["example.org/Bucket new"] == nil {
		t.Fatalf("problems: %v", problems)
	}
}
