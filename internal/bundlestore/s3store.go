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

	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// S3 is a bundle store in one S3 bucket.
type S3 struct {
	Client *s3.Client
	Region string
	Bucket string
}

// String names the store as <region>/<bucket>.
func (s S3) String() string { return s.Region + "/" + s.Bucket }

// Head reports an object and the end of its lock.
func (s S3) Head(ctx context.Context, key string) (bool, time.Time, error) {
	h, err := s.Client.Head(ctx, s.Bucket, key)
	if store.StatusOf(err) == http.StatusNotFound {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	var until time.Time
	if v := h.Get(s3.HeaderLockUntil); v != "" {
		if until, err = time.Parse(time.RFC3339, v); err != nil {
			return true, time.Time{}, fmt.Errorf("head %s: lock until %q: %w", key, v, err)
		}
	}
	return true, until, nil
}

// Put streams a file, which the store checks against its SHA-256.
func (s S3) Put(ctx context.Context, key, path string, size int64, sha256Hex string) error {
	sum, err := hex.DecodeString(sha256Hex)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = s.Client.PutStream(ctx, s.Bucket, key, f, size, base64.StdEncoding.EncodeToString(sum), nil)
	return err
}

// Get reads an object whole.
func (s S3) Get(ctx context.Context, key string, limit int64) ([]byte, error) {
	return s.Client.Get(ctx, s.Bucket, key, limit)
}

// Download writes an object to a new file; the caller verifies its bytes.
func (s S3) Download(ctx context.Context, key, path string) (err error) {
	body, size, _, err := s.Client.OpenChecksum(ctx, s.Bucket, key)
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
func (s S3) List(ctx context.Context, prefix string) ([]string, error) {
	objects, err := s.Client.List(ctx, s.Bucket, prefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(objects))
	for i, o := range objects {
		keys[i] = o.Key
	}
	return keys, nil
}
