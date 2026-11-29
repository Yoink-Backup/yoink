// Package backend opens a store of any backend kind from its description: the one place that knows every driver of
// internal/store. A BackupStore names its driver and its settings; Open returns the driver's store.Store.
package backend

import (
	"fmt"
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

// Drivers are the backend kinds Open knows, sorted.
var Drivers = []string{azblob.Driver, gcs.Driver, s3.Driver}

// Open is the store of a bucket with a key.
func Open(s Spec, key store.Credentials) (store.Store, error) {
	switch s.Driver {
	case s3.Driver:
		if s.Region == "" {
			return nil, fmt.Errorf("the s3 driver needs a region")
		}
		addr, err := s3.ParseAddress(s.Endpoint, s.PathStyle)
		if err != nil {
			return nil, err
		}
		return s3.New(s.Region, addr.Bucket, key).Bucket(s.Bucket), nil
	case gcs.Driver:
		return gcs.New(gcs.Config{Endpoint: s.Endpoint, Bucket: s.Bucket, Key: key, Days: s.Days})
	case azblob.Driver:
		return azblob.New(azblob.Config{Endpoint: s.Endpoint, Container: s.Bucket, Key: key, AccountKey: s.AccountKey})
	default:
		return nil, fmt.Errorf("no driver %q, only %s", s.Driver, strings.Join(Drivers, ", "))
	}
}

// Check says what of a Spec its driver cannot use, without a key.
func Check(s Spec) error {
	if !slices.Contains(Drivers, s.Driver) {
		return fmt.Errorf("no driver %q, only %s", s.Driver, strings.Join(Drivers, ", "))
	}
	if s.Bucket == "" {
		return fmt.Errorf("no bucket")
	}
	if !strings.HasPrefix(s.Endpoint, "https://") {
		return fmt.Errorf("its endpoint is no https base URL")
	}
	_, err := Open(s, store.Credentials{})
	return err
}

// Capabilities are a driver's capabilities, false for a driver Open does not know.
func Capabilities(driver string) (store.Capabilities, bool) {
	s := Spec{Driver: driver, Endpoint: "https://account.example.com", Region: "region", Bucket: "bucket"}
	st, err := Open(s, store.Credentials{})
	if err != nil {
		return store.Capabilities{}, false
	}
	return st.Capabilities(), true
}
