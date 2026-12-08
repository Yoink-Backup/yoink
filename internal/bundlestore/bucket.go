package bundlestore

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Bucket is a bundle store in one bucket of any backend, through its driver's store.
type Bucket struct {
	Store store.Store
	Name  string // names the store in messages, such as <region>/<bucket>
}

// String is the store's Name.
func (b Bucket) String() string { return b.Name }

// Head reports an object and the end of its lock.
func (b Bucket) Head(ctx context.Context, key string) (bool, time.Time, error) {
	info, err := b.Store.Head(ctx, key, "")
	if store.StatusOf(err) == http.StatusNotFound {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	return true, info.Lock.Until, nil
}

// ReplacesLocked says whether the backend writes an object anew while its lock still runs.
func (b Bucket) ReplacesLocked() bool { return b.Store.Capabilities().ReplacesLocked }

// Put streams a file, which the store checks against its SHA-256.
func (b Bucket) Put(ctx context.Context, key, path string, size int64, sha256Hex string) error {
	sum, err := hex.DecodeString(sha256Hex)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = b.Store.PutStream(ctx, key, f, size, base64.StdEncoding.EncodeToString(sum), false)
	return err
}

// Get reads an object whole.
func (b Bucket) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	return b.Store.Get(ctx, key, "", "", limit)
}

// Download writes an object to a new file; the caller verifies its bytes.
func (b Bucket) Download(ctx context.Context, key, path string) (err error) {
	body, size, _, err := b.Store.OpenChecked(ctx, key)
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, body)
	if err = errors.Join(err, f.Close()); err == nil && size >= 0 && n != size {
		err = fmt.Errorf("get %s: %d of %d bytes", key, n, size)
	}
	if err != nil {
		return errors.Join(err, os.Remove(path))
	}
	return nil
}

// List lists the keys below prefix.
func (b Bucket) List(ctx context.Context, prefix string) ([]string, error) {
	objects, err := b.Store.List(ctx, prefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(objects))
	for i, o := range objects {
		keys[i] = o.Key
	}
	return keys, nil
}
