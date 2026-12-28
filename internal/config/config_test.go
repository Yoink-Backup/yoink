package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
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

// A platform file is read strictly: a key the program does not know, such as an earlier chart's archiveBuckets or
// snapshotRepositories, fails the load and names the key, so a stale chart is noticed instead of ignored.
func TestLoadRefusesAnIncompleteOrUnknownPlatform(t *testing.T) {
	dir := t.TempDir()
	head := `{"cluster":"lab","captureSite":"region-a","defaultTier":"t2","objectsClass":"r60"`
	for name, text := range map[string]string{
		"good":                 head + `}`,
		"good whitespace":      head + "}\n\t",
		"second document":      head + "} {}",
		"trailing junk":        head + "} !",
		"good budget":          head + `,"copyBudgetSeconds":3600}`,
		"no capture site":      `{"cluster":"lab","defaultTier":"t2","objectsClass":"r60"}`,
		"no default tier":      `{"cluster":"lab","captureSite":"region-a","objectsClass":"r60"}`,
		"no objects":           `{"cluster":"lab","captureSite":"region-a","defaultTier":"t2"}`,
		"archiveBuckets":       head + `,"archiveBuckets":[{"namespace":"logs","dataSet":"archive","tier":"logs","prefix":"events/"}]}`,
		"snapshotRepositories": head + `,"snapshotRepositories":[{"namespace":"search","dataSet":"snapshots","tier":"search","prefix":"repo/","latest":"index.latest"}]}`,
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		_ = os.WriteFile(path, []byte(text), 0o600)
		p, err := config.Load(path)
		if (err == nil) != strings.HasPrefix(name, "good") {
			t.Errorf("%s: %v", name, err)
		}
		if strings.HasSuffix(name, "s") && !strings.HasPrefix(name, "no") && (err == nil || !strings.Contains(err.Error(), name)) {
			t.Errorf("%s: the error does not name the key: %v", name, err)
		}
		if name == "good" && p.Options() != (placement.Options{CaptureSite: "region-a", DefaultTier: "t2", ObjectsClass: "r60"}) {
			t.Errorf("options %+v", p.Options())
		}
	}
}

func TestExpiredIsTheStoresDaysAfterTheTime(t *testing.T) {
	made := time.Date(2026, 11, 26, 1, 8, 0, 0, time.UTC)
	for _, c := range []struct {
		made time.Time
		days int
		now  time.Time
		want bool
	}{
		{made, 30, made.AddDate(0, 0, 30).Add(-time.Second), false},
		{made, 30, made.AddDate(0, 0, 30), true},
		// what is unknown never ends a copy
		{time.Time{}, 30, made, false},
		{made, 0, made.AddDate(10, 0, 0), false},
	} {
		if got := config.Expired(c.made, c.days, c.now); got != c.want {
			t.Errorf("%v, %d days, at %v: %v", c.made, c.days, c.now, got)
		}
	}
}
