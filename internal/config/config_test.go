package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// An identity's key directory holds one directory per site, each with the files access_key and secret_key: the hosting
// composes each site's key, the program takes it as it is.
func TestKeyReadsTheSitesDirectoryAsItIs(t *testing.T) {
	dir := t.TempDir()
	for site, access := range map[string]string{"region-a": "KEY-A", "region-b": "KEY-B@elsewhere"} {
		_ = os.MkdirAll(filepath.Join(dir, site), 0o700)
		_ = os.WriteFile(filepath.Join(dir, site, "access_key"), []byte(access+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, site, "secret_key"), []byte("secret-"+site+"\n"), 0o600)
	}
	for site, want := range map[string]store.Credentials{
		"region-a": {AccessKey: "KEY-A", SecretKey: "secret-region-a"},
		"region-b": {AccessKey: "KEY-B@elsewhere", SecretKey: "secret-region-b"},
	} {
		if got, err := config.Key(dir, site); err != nil || got != want {
			t.Errorf("%s: %+v %v", site, got, err)
		}
	}
	if _, err := config.Key(dir, "region-c"); err == nil || !strings.Contains(err.Error(), "region-c") {
		t.Errorf("a site without a key directory: %v", err)
	}
	if _, err := config.Key(dir, ""); err == nil {
		t.Error("a key of no site")
	}
}

func TestKeyReadsAClientIdentity(t *testing.T) {
	dir := t.TempDir()
	write := func(site string, files map[string]string) {
		_ = os.MkdirAll(filepath.Join(dir, site), 0o700)
		for name, value := range files {
			_ = os.WriteFile(filepath.Join(dir, site, name), []byte(value+"\n"), 0o600)
		}
	}
	write("secret", map[string]string{"tenant_id": "tenant", "client_id": "client", "client_secret": "s3cret"})
	write("federated", map[string]string{"tenant_id": "tenant", "client_id": "client", "federated_token": "eyJ.token"})
	write("half", map[string]string{"tenant_id": "tenant"})
	write("access-only", map[string]string{"access_key": "KEY"})
	for site, want := range map[string]store.Credentials{
		"secret":    {Tenant: "tenant", Client: "client", ClientSecret: "s3cret"},
		"federated": {Tenant: "tenant", Client: "client", FederatedToken: "eyJ.token"},
	} {
		if got, err := config.Key(dir, site); err != nil || got != want {
			t.Errorf("%s: %+v %v", site, got, err)
		}
	}
	for _, site := range []string{"half", "access-only"} {
		if got, err := config.Key(dir, site); err == nil {
			t.Errorf("%s: an incomplete key read as %v", site, got)
		}
	}
	if s := (store.Credentials{Tenant: "tenant", Client: "client", ClientSecret: "s3cret"}).String(); strings.Contains(s, "s3cret") {
		t.Errorf("String prints the secret: %s", s)
	}
}

func TestLoadRefusesAnIncompletePlatform(t *testing.T) {
	dir := t.TempDir()
	head := `{"cluster":"lab","captureSite":"region-a","defaultTier":"t2","objectsClass":"r60"`
	for name, text := range map[string]string{
		"good":            head + `}`,
		"no capture site": `{"cluster":"lab","defaultTier":"t2","objectsClass":"r60"}`,
		"no default tier": `{"cluster":"lab","captureSite":"region-a","objectsClass":"r60"}`,
		"no objects":      `{"cluster":"lab","captureSite":"region-a","defaultTier":"t2"}`,
		"good archive":    head + `,"archiveBuckets":[{"namespace":"logs","dataSet":"archive","tier":"logs","prefix":"events/","sourceSite":"logs"}]}`,
		"archive no tier": head + `,"archiveBuckets":[{"namespace":"logs","dataSet":"archive","prefix":"events/"}]}`,
		"archive prefix":  head + `,"archiveBuckets":[{"namespace":"logs","dataSet":"archive","tier":"logs","prefix":"events"}]}`,
		"archive name":    head + `,"archiveBuckets":[{"namespace":"Logs","dataSet":"archive","tier":"logs","prefix":"events/"}]}`,
		"good snapshots":  head + `,"snapshotRepositories":[{"namespace":"search","dataSet":"snapshots","tier":"search","prefix":"repo/","latest":"index.latest"}]}`,
		"no latest":       head + `,"snapshotRepositories":[{"namespace":"search","dataSet":"snapshots","tier":"search","prefix":"repo/"}]}`,
		"latest a path":   head + `,"snapshotRepositories":[{"namespace":"search","dataSet":"snapshots","tier":"search","prefix":"repo/","latest":"a/b"}]}`,
		"named twice": head + `,"archiveBuckets":[{"namespace":"logs","dataSet":"x","tier":"logs","prefix":"events/"}],` +
			`"snapshotRepositories":[{"namespace":"logs","dataSet":"x","tier":"search","prefix":"repo/","latest":"index.latest"}]}`,
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		_ = os.WriteFile(path, []byte(text), 0o600)
		p, err := config.Load(path)
		if (err == nil) != strings.HasPrefix(name, "good") {
			t.Errorf("%s: %v", name, err)
		}
		if name == "good" && p.Options() != (placement.Options{CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60"}) {
			t.Errorf("options %+v", p.Options())
		}
	}
}

// sourcesSpec is the two-site placement with an archive bucket's plan logs (its bucket at region-a, made into b-r397
// at region-b) and a snapshot repository's plan search (its bucket at region-a, made into region-b's points).
func sourcesSpec() placementtest.Spec {
	return placementtest.Pair().
		Source("logs", placementtest.Store{Bucket: "archive", Days: 397}, "r397", placementtest.Store{Bucket: "b-r397", Days: 397}).
		Source("search", placementtest.Store{Bucket: "snaps", Days: 30}, "r30", placementtest.Store{})
}

// An archive bucket and a snapshot repository are the capture copies of their tiers' plans: the copier makes their
// points in the copy that reads from them, with the key of their source site.
func TestSourcesResolveTheirTiersPlans(t *testing.T) {
	pl := placementtest.Read(t, sourcesSpec())
	p := config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60",
		ArchiveBuckets:       []config.ArchiveBucket{{Namespace: "logs", Name: "archive", Tier: "logs", Prefix: "events/", SourceSite: "logs"}},
		SnapshotRepositories: []config.SnapshotRepository{{Namespace: "search", Name: "snapshots", Tier: "Search", Prefix: "repo/", Latest: "index.latest"}},
	}
	sources, err := p.Sources(pl)
	if err != nil || len(sources) != 2 {
		t.Fatalf("%v %v", sources, err)
	}
	a, s := sources[0], sources[1]
	if a.Archive == nil || a.DataSet.String() != "logs/archive" || a.Capture.Store.Bucket != "archive" || a.Made.Store.Bucket != "b-r397" || a.KeySite != "logs" {
		t.Errorf("archive %+v", a)
	}
	if s.Snapshot == nil || s.Capture.Store.Bucket != "snaps" || s.Made.Store.Bucket != "b-r30" || s.Made.Site.Objects.Bucket != "b-r60" || s.KeySite != "region-a" {
		t.Errorf("snapshots %+v", s)
	}
}

// A source that cannot be resolved is left out with its error, and the others go on.
func TestASourceWithoutAPlanOfItsOwnIsLeftOut(t *testing.T) {
	spec := sourcesSpec()
	// a plan whose capture copy no later copy reads from
	spec.Sites["region-a"]["lonely"] = placementtest.Store{Bucket: "lonely", Days: 397}
	spec.Plans["lonely"] = placementtest.Plan{Copies: []placementtest.Copy{
		{Name: "bucket", Site: "region-a", Class: "lonely", From: []string{placement.Capture}},
	}, Records: []placementtest.Record{{Site: "region-a", Class: "r730"}}, Tiers: []string{"lonely"}}
	pl := placementtest.Read(t, spec)
	good := config.ArchiveBucket{Namespace: "logs", Name: "archive", Tier: "logs", Prefix: "events/"}
	for name, a := range map[string]config.ArchiveBucket{
		"no such tier":     {Namespace: "logs", Name: "gone", Tier: "gone", Prefix: "events/"},
		"the default plan": {Namespace: "logs", Name: "default", Tier: "t2", Prefix: "events/"},
		"no made copy":     {Namespace: "logs", Name: "lonely", Tier: "lonely", Prefix: "events/"},
		"shares a bucket":  {Namespace: "logs", Name: "shared", Tier: "search", Prefix: "events/"},
	} {
		p := config.Platform{Cluster: "lab", CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60",
			ArchiveBuckets: []config.ArchiveBucket{good, a}}
		sources, err := p.Sources(pl)
		if err == nil || !strings.Contains(err.Error(), "logs/"+a.Name) || len(sources) != 1 || sources[0].DataSet.Name != "archive" {
			t.Errorf("%s: %v %v", name, sources, err)
		}
	}
}
