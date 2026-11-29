// Package config is what the chart adds, in a file, to the administrator's placement (package placement) for the
// copier, the age reader and the archive drill: the cluster, the site the worker captures at, the cluster's default
// tier, the store class of the objects that points reference, and the locked buckets of other writers whose points the
// copier makes itself (archive buckets and snapshot repositories). Every site, store and bucket else comes from the
// placement's cluster-scoped kinds.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// ArchiveBucket is a locked bucket of another writer that only ever adds objects, below Prefix one directory per source
// and below it one per event date (package archivebucket), such as a log archive. It is the capture copy of its tier's
// plan: the copier makes one point of each arrival window, encrypted, in the copy that reads from it (Source.Made), and
// copies those points on to the plan's later copies.
type ArchiveBucket struct {
	Namespace  string `json:"namespace"`            // the data set's namespace, whose key the backups are encrypted to
	Name       string `json:"dataSet"`              // the data set's name
	Tier       string `json:"tier"`                 // the BackupTier whose plan's capture copy is the bucket
	Prefix     string `json:"prefix"`               // the directory the sources' directories lie in, ending in /
	SourceSite string `json:"sourceSite,omitempty"` // the site whose key reads it (Key); empty: the capture site's
}

// DataSet is the archive bucket's data set in the cluster.
func (a ArchiveBucket) DataSet(cluster string) repository.DataSet {
	return repository.DataSet{Cluster: cluster, Namespace: a.Namespace, Name: a.Name}
}

// SnapshotRepository is another writer's locked bucket that holds a snapshot repository below Prefix: files that its
// snapshots share, which the writer adds and deletes, and Latest, the object below Prefix it rewrites last whenever the
// repository changes (an index generation). It is the capture copy of its tier's plan: the copier makes each state of
// it a point in the copy that reads from it (Source.Made), referencing every file once stored in that site's objects
// store (package copier, snapshot_repository.go), and copies those points on to the plan's later copies.
type SnapshotRepository struct {
	Namespace  string `json:"namespace"`            // the data set's namespace, whose key the copies are encrypted to
	Name       string `json:"dataSet"`              // the data set's name
	Tier       string `json:"tier"`                 // the BackupTier whose plan's capture copy is the bucket
	Prefix     string `json:"prefix"`               // the repository's directory, ending in /
	Latest     string `json:"latest"`               // the name below Prefix that changes last with every new state
	SourceSite string `json:"sourceSite,omitempty"` // the site whose key reads it; empty: the capture site's
}

// DataSet is the snapshot repository's data set in the cluster.
func (s SnapshotRepository) DataSet(cluster string) repository.DataSet {
	return repository.DataSet{Cluster: cluster, Namespace: s.Namespace, Name: s.Name}
}

// Platform is a cluster's part of the placement.
type Platform struct {
	Cluster string `json:"cluster"`
	// CaptureSite is the site the workers write their points and records at, through the broker's grant
	CaptureSite string `json:"captureSite"`
	// DefaultTier is the tier of a point whose own tier is gone
	DefaultTier string `json:"defaultTier"`
	// ObjectsClass is the store class of the objects that points reference: every site of a point copy has one
	ObjectsClass string `json:"objectsClass"`
	// CopyBudgetSeconds is how long the copier may take for one copier write after another, its schedule's period and
	// a pass: a point may reach a copy that many seconds later per hop from capture (0: not said)
	CopyBudgetSeconds    int                  `json:"copyBudgetSeconds,omitempty"`
	ArchiveBuckets       []ArchiveBucket      `json:"archiveBuckets,omitempty"`
	SnapshotRepositories []SnapshotRepository `json:"snapshotRepositories,omitempty"`
}

// Options are the platform's additions to the placement.
func (p Platform) Options() placement.Options {
	return placement.Options{CaptureSite: p.CaptureSite, DefaultTier: p.DefaultTier, ObjectsClass: p.ObjectsClass}
}

// Load reads and checks the file.
func Load(path string) (Platform, error) {
	var p Platform
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	if p.Cluster == "" || p.CaptureSite == "" || p.DefaultTier == "" || p.ObjectsClass == "" {
		return p, errors.New("the platform needs its cluster, capture site, default tier and objects class")
	}
	seen := map[repository.DataSet]bool{}
	check := func(ds repository.DataSet, tier, prefix string) error {
		if err := ds.Validate(); err != nil {
			return err
		}
		if seen[ds] {
			return fmt.Errorf("%s is named twice", ds)
		}
		seen[ds] = true
		if tier == "" || !strings.HasSuffix(prefix, "/") {
			return errors.New("it needs its tier and its prefix ending in /")
		}
		return nil
	}
	for _, a := range p.ArchiveBuckets {
		if err := check(a.DataSet(p.Cluster), a.Tier, a.Prefix); err != nil {
			return p, fmt.Errorf("archive bucket %s: %w", a.Name, err)
		}
	}
	for _, sr := range p.SnapshotRepositories {
		if err := check(sr.DataSet(p.Cluster), sr.Tier, sr.Prefix); err != nil {
			return p, fmt.Errorf("snapshot repository %s: %w", sr.Name, err)
		}
		if sr.Latest == "" || strings.Contains(sr.Latest, "/") {
			return p, fmt.Errorf("snapshot repository %s needs the name of its latest object below its prefix", sr.Name)
		}
	}
	return p, nil
}

// Source is an archive bucket or a snapshot repository resolved by its tier's plan.
type Source struct {
	Archive  *ArchiveBucket      // set for an archive bucket
	Snapshot *SnapshotRepository // set for a snapshot repository
	DataSet  repository.DataSet
	Plan     placement.Plan
	// Capture is the plan's capture copy, whose store is the other writer's bucket
	Capture placement.Copy
	// Made is the first copy that reads from the capture copy, which the copier makes the points in; the plan's other
	// copies that read from the capture copy are copied from it, as every later copy is
	Made placement.Copy
	// KeySite is the site whose key reads the bucket (Key)
	KeySite string
}

// Sources resolves the archive buckets and snapshot repositories by their tiers' plans. A source needs a plan of its
// own: a plan whose capture copy is another writer's bucket holds no worker's points, so it may be neither the default
// tier's nor another source's, and no other plan keeps a copy in that bucket. An archive bucket's points are made in a
// store of their own too; a snapshot repository's lie beside the workers' points. One that cannot be resolved is left
// out and its error returned, so the others go on.
func (p Platform) Sources(pl placement.Placement) ([]Source, error) {
	var out []Source
	var errs []error
	defaultPlan, _, _ := pl.PlanOf(p.DefaultTier)
	plansOf := map[string][]string{} // store name => the plans with a copy in it
	for _, plan := range pl.Plans() {
		for _, c := range plan.Copies {
			plansOf[c.Store.Name] = append(plansOf[c.Store.Name], plan.Name)
		}
	}
	shared := func(store, plan string) bool {
		return slices.ContainsFunc(plansOf[store], func(other string) bool { return other != plan })
	}
	taken := map[string]bool{} // plans of earlier sources
	add := func(s Source, tier, site string) {
		plan, fallback, err := pl.PlanOf(tier)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", s.DataSet, err))
			return
		case fallback:
			errs = append(errs, fmt.Errorf("%s: no tier %s", s.DataSet, tier))
			return
		case plan.Name == defaultPlan.Name || taken[plan.Name]:
			errs = append(errs, fmt.Errorf("%s: tier %s has the plan %s of the default tier or of another source; another writer's bucket needs a plan of its own", s.DataSet, tier, plan.Name))
			return
		}
		s.Plan = plan
		for _, c := range plan.Copies {
			if c.Captured() {
				s.Capture = c
			}
		}
		for _, c := range plan.Copies {
			if !c.Captured() && slices.Contains(c.From, s.Capture.Name) {
				s.Made = c
				break
			}
		}
		switch {
		case s.Made.Name == "":
			errs = append(errs, fmt.Errorf("%s: plan %s has no copy that reads from its capture copy", s.DataSet, plan.Name))
			return
		case shared(s.Capture.Store.Name, plan.Name) || (s.Archive != nil && shared(s.Made.Store.Name, plan.Name)):
			errs = append(errs, fmt.Errorf("%s: plan %s shares its bucket or the store its points are made in with another plan", s.DataSet, plan.Name))
			return
		}
		taken[plan.Name] = true
		s.KeySite = site
		if s.KeySite == "" {
			s.KeySite = p.CaptureSite
		}
		out = append(out, s)
	}
	for i := range p.ArchiveBuckets {
		a := &p.ArchiveBuckets[i]
		add(Source{Archive: a, DataSet: a.DataSet(p.Cluster)}, a.Tier, a.SourceSite)
	}
	for i := range p.SnapshotRepositories {
		sr := &p.SnapshotRepositories[i]
		add(Source{Snapshot: sr, DataSet: sr.DataSet(p.Cluster)}, sr.Tier, sr.SourceSite)
	}
	return out, errors.Join(errs...)
}

// Key reads an identity's key for one site from the files of dir/<site>: access_key and secret_key for a key of two
// parts, or tenant_id, client_id and either client_secret or federated_token for a client identity (store.Credentials).
// An identity's key directory holds one directory per site, a site of its stores or an archive bucket's source site,
// each with the files, as the hosting composes them; the program uses a key as it is. It is read at every use, so a
// rotated key or a renewed federated token needs no restart.
func Key(dir, site string) (store.Credentials, error) {
	if site == "" || strings.ContainsAny(site, `/\`) || site == "." || site == ".." {
		return store.Credentials{}, fmt.Errorf("no key directory for site %q", site)
	}
	if _, err := os.Stat(filepath.Join(dir, site)); err != nil {
		return store.Credentials{}, fmt.Errorf("the key of site %s: %w", site, err)
	}
	files := map[string]string{}
	for _, name := range []string{"access_key", "secret_key", "tenant_id", "client_id", "client_secret", "federated_token"} {
		b, err := os.ReadFile(filepath.Join(dir, site, name))
		switch {
		case err == nil:
			files[name] = strings.TrimSpace(string(b))
		case !errors.Is(err, fs.ErrNotExist):
			return store.Credentials{}, fmt.Errorf("the key of site %s: %w", site, err)
		}
	}
	c := store.Credentials{AccessKey: files["access_key"], SecretKey: files["secret_key"], Tenant: files["tenant_id"],
		Client: files["client_id"], ClientSecret: files["client_secret"], FederatedToken: files["federated_token"]}
	switch {
	case c.Tenant != "" || c.Client != "":
		if c.Tenant == "" || c.Client == "" || (c.ClientSecret == "") == (c.FederatedToken == "") || c.AccessKey != "" || c.SecretKey != "" {
			return store.Credentials{}, fmt.Errorf("the key of site %s: a client identity needs tenant_id, client_id and either client_secret or federated_token, nothing else", site)
		}
	case c.AccessKey == "" || c.SecretKey == "":
		return store.Credentials{}, fmt.Errorf("the key of site %s: it needs access_key and secret_key, or a client identity", site)
	}
	return c, nil
}

// RetainUntil is the lock of an object written at t in a store that locks for days.
func RetainUntil(t time.Time, days int) time.Time { return t.UTC().AddDate(0, 0, days) }
