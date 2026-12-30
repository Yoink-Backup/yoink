package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// testSite is a --test-site of the broker: a site whose copies scheduled restore tests may read, and how to reach it.
type testSite struct {
	Name         string `json:"name"`
	Driver       string `json:"driver"`
	Endpoint     string `json:"endpoint"`
	Region       string `json:"region"`
	PathStyle    bool   `json:"pathStyle"`
	AccountKey   bool   `json:"accountKey"`
	BackupBucket string `json:"backupBucket"`
	ObjectBucket string `json:"objectBucket"`
}

// parseTestSites reads the broker's --test-site flags: the sites' buckets, and what opens one with the site's key. The
// capture site is none of them, since the writer's key reads it.
func parseTestSites(flags []string, capture string) (map[string]broker.TestSite, func(site, bucket string, key store.Credentials) (store.Store, error), error) {
	sites, specs := map[string]broker.TestSite{}, map[string]backend.Spec{}
	for _, raw := range flags {
		var s testSite
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&s); err != nil {
			return nil, nil, fmt.Errorf("--test-site: %w", err)
		}
		if s.Driver == "" {
			s.Driver = s3.Driver
		}
		_, twice := sites[s.Name]
		switch {
		case s.Name == "" || strings.ContainsAny(s.Name, `/\`) || s.BackupBucket == "" || s.ObjectBucket == "":
			return nil, nil, errors.New("--test-site: name, backupBucket and objectBucket are required, and a name holds no slash")
		case s.Name == capture:
			return nil, nil, fmt.Errorf("--test-site: %s is the capture site, whose copies the writer's key reads", s.Name)
		case twice:
			return nil, nil, fmt.Errorf("--test-site: two of site %s", s.Name)
		}
		spec := backend.Spec{Driver: s.Driver, Endpoint: s.Endpoint, Region: s.Region, PathStyle: s.PathStyle, AccountKey: s.AccountKey}
		for _, bucket := range []string{s.BackupBucket, s.ObjectBucket} {
			spec.Bucket = bucket
			if err := backend.Check(spec); err != nil {
				return nil, nil, fmt.Errorf("--test-site %s: the repository %s: %w", s.Name, bucket, err)
			}
		}
		sites[s.Name], specs[s.Name] = broker.TestSite{BackupBucket: s.BackupBucket, ObjectBucket: s.ObjectBucket}, spec
	}
	return sites, func(site, bucket string, key store.Credentials) (store.Store, error) {
		spec, ok := specs[site]
		if !ok {
			return nil, fmt.Errorf("no --test-site %s", site)
		}
		spec.Bucket = bucket
		return backend.Open(spec, key)
	}, nil
}
