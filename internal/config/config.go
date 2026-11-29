// Package config is what the chart adds, in a file, to the administrator's placement (package placement) for the
// copier and the age reader: the cluster, the site the worker captures at, the cluster's default tier, the store class
// of the objects that points reference and the copier's delay budget. Every site, store and bucket else comes from the
// placement's cluster-scoped kinds.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/s3"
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
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, fmt.Errorf("%s: %w", path, err)
	}
	if p.Cluster == "" || p.CaptureSite == "" || p.DefaultTier == "" || p.ObjectsClass == "" {
		return p, errors.New("the platform needs its cluster, capture site, default tier and objects class")
	}
	return p, nil
}

// Key reads an identity's key for one site from the files access_key and secret_key of dir/<site>: an identity's key
// directory holds one directory per site of its stores, each with the files, as the hosting composes them; the program
// uses a key as it is. It is read at every use, so a rotated key needs no restart.
func Key(dir, site string) (s3.Credentials, error) {
	if site == "" || strings.ContainsAny(site, `/\`) || site == "." || site == ".." {
		return s3.Credentials{}, fmt.Errorf("no key directory for site %q", site)
	}
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, site, name))
		return strings.TrimSpace(string(b)), err
	}
	access, err := read("access_key")
	if err != nil {
		return s3.Credentials{}, fmt.Errorf("the key of site %s: %w", site, err)
	}
	secret, err := read("secret_key")
	if err != nil {
		return s3.Credentials{}, fmt.Errorf("the key of site %s: %w", site, err)
	}
	return s3.Credentials{AccessKey: access, SecretKey: secret}, nil
}

// RetainUntil is the lock of an object written at t in a store that locks for days.
func RetainUntil(t time.Time, days int) time.Time { return t.UTC().AddDate(0, 0, days) }
