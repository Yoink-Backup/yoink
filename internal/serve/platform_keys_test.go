package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// sourcesSpec is the two-site placement with an archive bucket's plan logs, whose bucket lies at region-a.
func sourcesSpec() placementtest.Spec {
	return placementtest.Pair().
		Source("logs", placementtest.Store{Bucket: "archive", Days: 397}, "r397", placementtest.Store{Bucket: "b-r397", Days: 397})
}

var platform = config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60",
	ArchiveBuckets: []config.ArchiveBucket{{Namespace: "logs", Name: "archive", Tier: "logs", SourceSite: "logs", Prefix: "events/"}}}

// Each site's stores are read with the identity's key of that site, and an archive bucket's own bucket with the key of
// its source site: the keys come as the hosting composed them, one directory per site.
func TestEachSiteIsReadWithItsOwnKey(t *testing.T) {
	dir := t.TempDir()
	for site, access := range map[string]string{"region-a": "key-a", "region-b": "key-b", "logs": "key-logs"} {
		_ = os.MkdirAll(filepath.Join(dir, site), 0o700)
		_ = os.WriteFile(filepath.Join(dir, site, "access_key"), []byte(access+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, site, "secret_key"), []byte("s\n"), 0o600)
	}
	locations, err := reader.Locations(platform, placementtest.Read(t, sourcesSpec()), openStore(dir))
	if err != nil || len(locations) != 2 {
		t.Fatalf("locations %+v: %v", locations, err)
	}
	for _, l := range locations {
		for _, target := range l.Targets {
			want := map[string]string{"region-a": "key-a", "region-b": "key-b"}[l.Name]
			if target.Store.Bucket == "archive" {
				want = "key-logs"
			}
			if got := target.Client.(*s3.Bucket).Client.Creds.AccessKey; got != want {
				t.Errorf("%s/%s is read with %s, not %s", l.Name, target.Store.Bucket, got, want)
			}
		}
	}
	if _, err := reader.Locations(platform, placementtest.Read(t, sourcesSpec()), openStore(t.TempDir())); err == nil {
		t.Fatal("a key directory without the sites' keys")
	}
}

// The copier's dry run reads the placement from a cluster's rendered manifests, beside objects of other kinds, and
// writes nothing.
func TestTheCopiersDryRunReadsTheRenderedPlacement(t *testing.T) {
	dir := t.TempDir()
	var docs []string
	for _, u := range placementtest.Objects(sourcesSpec()) {
		out, _ := yaml.Marshal(u.Object)
		docs = append(docs, string(out))
	}
	docs = append(docs, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n")
	manifests := filepath.Join(dir, "manifests.yaml")
	_ = os.WriteFile(manifests, []byte("---\n"+strings.Join(docs, "---\n")), 0o600)
	conf := filepath.Join(dir, "platform.json")
	data, _ := json.Marshal(platform)
	_ = os.WriteFile(conf, data, 0o600)
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runCopier(context.Background(), []string{"--config", conf, "--check-placement", manifests, "--key-dir", filepath.Join(dir, "none")}, &out, log, "test"); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "site region-b (failure domain region-b): plan logs, copy remote: class r397, bucket b-r397") {
		t.Fatalf("no copy of the archive in\n%s", out.String())
	}
	broken := strings.ReplaceAll(string(data), `"tier":"logs"`, `"tier":"gone"`)
	_ = os.WriteFile(conf, []byte(broken), 0o600)
	if err := runCopier(context.Background(), []string{"--config", conf, "--check-placement", manifests}, &out, log, "test"); err == nil {
		t.Fatal("a source that cannot be followed fails the dry run")
	}
}

// check-deployment runs the copier's, the reader's and the drills' check of platform.json against the whole render: the
// placement it declares must resolve, with every source.
func TestTheDeploymentCheckResolvesThePlacement(t *testing.T) {
	dir := t.TempDir()
	var docs []string
	for _, u := range placementtest.Objects(sourcesSpec()) {
		out, _ := yaml.Marshal(u.Object)
		docs = append(docs, string(out))
	}
	render := filepath.Join(dir, "render.yaml")
	_ = os.WriteFile(render, []byte(strings.Join(docs, "---\n")), 0o600)
	conf := filepath.Join(dir, "platform.json")
	data, _ := json.Marshal(platform)
	_ = os.WriteFile(conf, data, 0o600)
	for _, command := range []string{"copier", "reader", "archive-drill", "point-files", "point-record"} {
		if err := DeploymentFiles[command]["config"](conf, render); err != nil {
			t.Errorf("%s: %v", command, err)
		}
	}
	_ = os.WriteFile(conf, []byte(strings.ReplaceAll(string(data), `"tier":"logs"`, `"tier":"gone"`)), 0o600)
	if err := DeploymentFiles["copier"]["config"](conf, render); err == nil {
		t.Error("a source whose tier is gone passes")
	}
}
