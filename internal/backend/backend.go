// Package backend opens a store of any backend kind from its description: the one place that knows every driver of
// internal/store. A BackupStore names its driver and its settings; Open returns the driver's store.Store.
package backend

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/azblob"
	"github.com/Yoink-Backup/yoink/internal/gcs"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Spec describes one bucket of one backend: what a BackupStore's backend says of it.
type Spec struct {
	Driver    string // the backend kind: Drivers
	Endpoint  string // the object storage's base URL
	Region    string // the region the store signs requests for, where the backend has regions
	PathStyle bool   // address the bucket by path instead of by host name, where the backend can do both
	Bucket    string // the bucket (or container)
	Days      int    // the bucket's default lock
	// AccountKey allows a key that controls the whole account (an Azure storage account key), where the driver's
	// default is a client identity scoped to the bucket.
	AccountKey bool
}

type driver struct {
	open         func(Spec, store.Credentials) (store.Store, error)
	capabilities func() store.Capabilities
}

var drivers = map[string]driver{
	s3.Driver:     {open: openS3, capabilities: s3.Capabilities},
	gcs.Driver:    {open: openGCS, capabilities: gcs.Capabilities},
	azblob.Driver: {open: openAzure, capabilities: azblob.Capabilities},
}

// Drivers are the backend kinds Open knows, sorted.
var Drivers = slices.Sorted(maps.Keys(drivers))

func openS3(s Spec, key store.Credentials) (store.Store, error) {
	if s.Region == "" {
		return nil, fmt.Errorf("the s3 driver needs a region")
	}
	addr, err := s3.ParseAddress(s.Endpoint, s.PathStyle)
	if err != nil {
		return nil, err
	}
	return s3.New(s.Region, addr.Bucket, key).Bucket(s.Bucket), nil
}

func openGCS(s Spec, key store.Credentials) (store.Store, error) {
	return gcs.New(gcs.Config{Endpoint: s.Endpoint, Bucket: s.Bucket, Key: key, Days: s.Days})
}

func openAzure(s Spec, key store.Credentials) (store.Store, error) {
	return azblob.New(azblob.Config{Endpoint: s.Endpoint, Container: s.Bucket, Key: key, AccountKey: s.AccountKey})
}

func lookup(name string) (driver, error) {
	d, ok := drivers[name]
	if !ok {
		return d, fmt.Errorf("no driver %q, only %s", name, strings.Join(Drivers, ", "))
	}
	return d, nil
}

// Open is the store of a bucket with a key.
func Open(s Spec, key store.Credentials) (store.Store, error) {
	d, err := lookup(s.Driver)
	if err != nil {
		return nil, err
	}
	return d.open(s, key)
}

// Check says what of a Spec its driver cannot use, without a key.
func Check(s Spec) error {
	d, err := lookup(s.Driver)
	if err != nil {
		return err
	}
	if s.Bucket == "" {
		return fmt.Errorf("no bucket")
	}
	if !strings.HasPrefix(s.Endpoint, "https://") {
		return fmt.Errorf("its endpoint is no https base URL")
	}
	_, err = d.open(s, store.Credentials{})
	return err
}

// Capabilities are a driver's capabilities, false for a driver Open does not know.
func Capabilities(driver string) (store.Capabilities, bool) {
	d, ok := drivers[driver]
	if !ok {
		return store.Capabilities{}, false
	}
	return d.capabilities(), true
}
