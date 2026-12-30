package serve

import (
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// The broker takes the sites whose copies restore tests read, each with its own endpoint, buckets and key, and starts
// with no site it could not read: a wrong one ends it at once, not a restore test a week later.
func TestTheBrokersTestSites(t *testing.T) {
	base := []string{"--cluster", "lab", "--region", "region-a", "--site", "site-a", "--region-endpoint", "region-a=https://s3.region-a.example.com",
		"--backup-bucket", "b", "--record-bucket", "r", "--object-bucket", "o",
		"--escrow", "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}
	const siteB = `{"name":"site-b","driver":"s3","endpoint":"https://s3.region-b.example.com","region":"region-b","backupBucket":"points-b","objectBucket":"objects-b"}`
	c, _, serving, err := brokerFlags(append(base, "--test-site="+siteB))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.TestSites["site-b"]; len(c.TestSites) != 1 || got != (broker.TestSite{BackupBucket: "points-b", ObjectBucket: "objects-b"}) || c.TestKeyDir != "/etc/yoink/test-reader" {
		t.Fatalf("%+v", c)
	}
	opened, err := serving.openTestSite("site-b", "points-b", store.Credentials{AccessKey: "a", SecretKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	grant, err := opened.GrantGet("k", "", time.Minute)
	if err != nil || !strings.Contains(grant.URL, "points-b") || !strings.Contains(grant.URL, "s3.region-b.example.com") {
		t.Fatalf("%+v %v", grant, err)
	}
	if _, err := serving.openTestSite("site-c", "points-b", store.Credentials{AccessKey: "a", SecretKey: "s"}); err == nil {
		t.Fatal("opened a site no flag names")
	}
	if c, _, _, err := brokerFlags(base); err != nil || len(c.TestSites) != 0 {
		t.Fatalf("without the flag: %+v %v", c.TestSites, err)
	}
	for name, sites := range map[string][]string{
		"the capture site":  {strings.Replace(siteB, "site-b", "site-a", 1)},
		"twice":             {siteB, siteB},
		"no bucket":         {strings.Replace(siteB, "objects-b", "", 1)},
		"no region":         {strings.Replace(siteB, `"region":"region-b",`, "", 1)},
		"unknown driver":    {strings.Replace(siteB, `"driver":"s3"`, `"driver":"tape"`, 1)},
		"a misspelt field":  {strings.Replace(siteB, "objectBucket", "objectsBucket", 1)},
		"a name with a dir": {strings.Replace(siteB, "site-b", "../writer", 1)},
	} {
		args := base
		for _, s := range sites {
			args = append(args[:len(args):len(args)], "--test-site="+s)
		}
		if _, _, _, err := brokerFlags(args); err == nil || !strings.Contains(err.Error(), "--test-site") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
