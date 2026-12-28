// Package config is what the chart adds, in a file, to the administrator's placement (package placement) for the
// copier and the age reader: the cluster, the site the worker captures at, the cluster's default tier, the store class
// of the objects that points reference and the copier's delay budget. Every site, store and bucket else comes from the
// placement's cluster-scoped kinds.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/strictjson"
)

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
	CopyBudgetSeconds int `json:"copyBudgetSeconds,omitempty"`
}

// Options are the platform's additions to the placement.
func (p Platform) Options() placement.Options {
	return placement.Options{CaptureSite: p.CaptureSite, DefaultTier: p.DefaultTier, ObjectsClass: p.ObjectsClass}
}

// Load reads and checks the file. A key it does not know fails the load, so a file of another version is noticed.
func Load(path string) (Platform, error) {
	var p Platform
	data, err := os.ReadFile(path)
	if err != nil {
		return p, err
	}
	if err := strictjson.Decode(data, &p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	if p.Cluster == "" || p.CaptureSite == "" || p.DefaultTier == "" || p.ObjectsClass == "" {
		return p, errors.New("the platform needs its cluster, capture site, default tier and objects class")
	}
	return p, nil
}

// Key reads an identity's key for one site from the files of dir/<site>: access_key and secret_key for a key of two
// parts, or tenant_id, client_id and either client_secret or federated_token for a client identity (store.Credentials).
// An identity's key directory holds one directory per site of its stores, each with the files, as the hosting composes
// them; the program uses a key as it is. It is read at every use, so a rotated key or a renewed federated token needs
// no restart.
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

// LockTolerance is how far a lock may by default lie from an object's listed write time plus the store's days: a store
// may start an upload's lock when the upload begins and list the object when it ends.
const LockTolerance = 15 * time.Minute

// RetainUntil is the lock of an object written at t in a store that locks for days.
func RetainUntil(t time.Time, days int) time.Time { return t.UTC().AddDate(0, 0, days) }

// Expired reports whether a store that locks for days may have disposed, at now, of what was made at t. An unknown
// time or lock never counts as expired.
func Expired(t time.Time, days int, now time.Time) bool {
	return !t.IsZero() && days > 0 && !now.Before(RetainUntil(t, days))
}
