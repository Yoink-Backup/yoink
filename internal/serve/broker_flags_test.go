package serve

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A broker started without --site, as by a deployment that predates the flag, reads its key from the directory named
// like its region: the capture site of a hosting whose sites are named like their regions.
func TestTheBrokersSiteDefaultsToItsRegion(t *testing.T) {
	base := []string{"--cluster", "lab", "--region", "region-a", "--region-endpoint", "region-a=https://s3.region-a.example.com",
		"--backup-bucket", "b", "--record-bucket", "r", "--object-bucket", "o",
		"--escrow", "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}
	c, _, _, err := brokerFlags(base)
	if err != nil || c.Site != "region-a" {
		t.Fatalf("without --site: site %q, %v", c.Site, err)
	}
	c, _, _, err = brokerFlags(append(base, "--site", "site-a"))
	if err != nil || c.Site != "site-a" || c.Region != "region-a" {
		t.Fatalf("with --site: %+v, %v", c, err)
	}
}

// The broker serves imports' Secrets from the namespace --import-namespace names, and opens an import's repository,
// <region>/<bucket>, at the S3 endpoint the import names.
func TestTheBrokerOpensAnImportsRepositoryAtItsEndpoint(t *testing.T) {
	_, _, serving, err := brokerFlags([]string{"--cluster", "lab", "--region", "region-a", "--region-endpoint", "region-a=https://s3.region-a.example.com",
		"--backup-bucket", "b", "--record-bucket", "r", "--object-bucket", "o", "--import-namespace", "backup",
		"--escrow", "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"})
	if err != nil || serving.importNamespace != "backup" {
		t.Fatalf("%+v %v", serving, err)
	}
	repo := api.ImportRepository{Site: "site-a", Bucket: "region-a/points", Endpoint: "https://s3.region-a.example.com/"}
	if _, err := openImport(repo, repo.Bucket, store.Credentials{AccessKey: "a", SecretKey: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := openImport(repo, "points", store.Credentials{AccessKey: "a", SecretKey: "s"}); err == nil {
		t.Fatal("opened a repository without its region")
	}
}
