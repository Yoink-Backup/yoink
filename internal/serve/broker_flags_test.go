package serve

import (
	"testing"
)

// A broker started without --site, as by a deployment that predates the flag, reads its key from the directory named
// like its region: the capture site of a hosting whose sites are named like their regions.
func TestTheBrokersSiteDefaultsToItsRegion(t *testing.T) {
	base := []string{"--cluster", "lab", "--region", "region-a", "--s3-endpoint", "region-a=https://s3.region-a.example.com",
		"--backup-bucket", "b", "--record-bucket", "r", "--object-bucket", "o",
		"--escrow", "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"}
	c, _, _, _, err := brokerFlags(base)
	if err != nil || c.Site != "region-a" {
		t.Fatalf("without --site: site %q, %v", c.Site, err)
	}
	c, _, _, _, err = brokerFlags(append(base, "--site", "site-a"))
	if err != nil || c.Site != "site-a" || c.Region != "region-a" {
		t.Fatalf("with --site: %+v, %v", c, err)
	}
}
