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
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

var platform = config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60"}

// brokenSpec is the two-site placement with a further plan whose remote copy names a store class no site has.
func brokenSpec() placementtest.Spec {
	s := placementtest.Pair()
	s.Plans["broken"] = placementtest.Plan{Copies: []placementtest.Copy{
		{Name: "primary", Site: "region-a", Class: "r30", From: []string{placement.Capture}},
		{Name: "remote", Site: "region-b", Class: "r90", From: []string{"primary"}},
	}, Records: []placementtest.Record{{Site: "region-a", Class: "r730"}}, Tiers: []string{"broken"}}
	return s
}

// render writes a spec's objects as a cluster's rendered manifests, beside an object of another kind.
func render(t *testing.T, s placementtest.Spec) string {
	t.Helper()
	var docs []string
	for _, u := range placementtest.Objects(s) {
		out, _ := yaml.Marshal(u.Object)
		docs = append(docs, string(out))
	}
	docs = append(docs, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n")
	path := filepath.Join(t.TempDir(), "manifests.yaml")
	_ = os.WriteFile(path, []byte("---\n"+strings.Join(docs, "---\n")), 0o600)
	return path
}

// platformFile writes the platform file.
func platformFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "platform.json")
	data, _ := json.Marshal(platform)
	_ = os.WriteFile(path, data, 0o600)
	return path
}

// Each site's stores are read with the identity's key of that site: the keys come as the hosting composed them, one
// directory per site.
func TestEachSiteIsReadWithItsOwnKey(t *testing.T) {
	dir := t.TempDir()
	for site, access := range map[string]string{"region-a": "key-a", "region-b": "key-b"} {
		_ = os.MkdirAll(filepath.Join(dir, site), 0o700)
		_ = os.WriteFile(filepath.Join(dir, site, "access_key"), []byte(access+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, site, "secret_key"), []byte("s\n"), 0o600)
	}
	locations, err := reader.Locations(placementtest.Read(t, placementtest.Pair()), openStore(dir))
	if err != nil || len(locations) != 2 {
		t.Fatalf("locations %+v: %v", locations, err)
	}
	for _, l := range locations {
		for _, target := range l.Targets {
			want := map[string]string{"region-a": "key-a", "region-b": "key-b"}[l.Name]
			if got := target.Client.(*s3.Bucket).Client.Creds.AccessKey; got != want {
				t.Errorf("%s/%s is read with %s, not %s", l.Name, target.Store.Bucket, got, want)
			}
		}
	}
	if _, err := reader.Locations(placementtest.Read(t, placementtest.Pair()), openStore(t.TempDir())); err == nil {
		t.Fatal("a key directory without the sites' keys")
	}
}

// The copier's dry run reads the placement from a cluster's rendered manifests, beside objects of other kinds, writes
// nothing and fails on a plan it cannot follow.
func TestTheCopiersDryRunReadsTheRenderedPlacement(t *testing.T) {
	conf := platformFile(t)
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	none := filepath.Join(t.TempDir(), "none")
	if err := runCopier(context.Background(), []string{"--config", conf, "--check-placement", render(t, placementtest.Pair()), "--key-dir", none}, &out, log); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "site region-b (failure domain region-b): plan pair, copy remote: class r30, bucket b-r30") {
		t.Fatalf("no remote copy in\n%s", out.String())
	}
	if err := runCopier(context.Background(), []string{"--config", conf, "--check-placement", render(t, brokenSpec()), "--key-dir", none}, &out, log); err == nil {
		t.Fatal("a plan that cannot be followed passes the dry run")
	}
}

// check-deployment runs the copier's and the reader's check of platform.json against the whole render: the placement
// it declares must resolve.
func TestTheDeploymentCheckResolvesThePlacement(t *testing.T) {
	conf := platformFile(t)
	good := render(t, placementtest.Pair())
	for _, command := range []string{"copier", "reader"} {
		if err := DeploymentFiles[command]["config"](conf, good); err != nil {
			t.Errorf("%s: %v", command, err)
		}
	}
	if err := DeploymentFiles["copier"]["config"](conf, render(t, brokenSpec())); err == nil {
		t.Error("a plan that cannot be followed passes")
	}
}
