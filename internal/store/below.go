package store

import (
	"context"
	"io"
	"strings"
	"time"
)

// Below is the part of a store below prefix: every key is taken and returned relative to it.
func Below(s Store, prefix string) Store { return below{s, prefix} }

type below struct {
	s      Store
	prefix string
}

func (b below) Capabilities() Capabilities { return b.s.Capabilities() }

func (b below) Put(ctx context.Context, key string, body []byte, ifAbsent bool) (string, error) {
	return b.s.Put(ctx, b.prefix+key, body, ifAbsent)
}

func (b below) Get(ctx context.Context, key, version, tag string, limit int64) ([]byte, error) {
	return b.s.Get(ctx, b.prefix+key, version, tag, limit)
}

func (b below) PutStream(ctx context.Context, key string, body io.Reader, size int64, checksum string, ifAbsent bool) (string, error) {
	return b.s.PutStream(ctx, b.prefix+key, body, size, checksum, ifAbsent)
}

func (b below) GetRange(ctx context.Context, key, version string, offset, length int64) ([]byte, error) {
	return b.s.GetRange(ctx, b.prefix+key, version, offset, length)
}

func (b below) Open(ctx context.Context, key, version string) (io.ReadCloser, error) {
	return b.s.Open(ctx, b.prefix+key, version)
}

func (b below) OpenChecked(ctx context.Context, key string) (io.ReadCloser, int64, string, error) {
	return b.s.OpenChecked(ctx, b.prefix+key)
}

func (b below) Head(ctx context.Context, key, version string) (Info, error) {
	return b.s.Head(ctx, b.prefix+key, version)
}

func (b below) List(ctx context.Context, prefix string) ([]Object, error) {
	objects, err := b.s.List(ctx, b.prefix+prefix)
	for i := range objects {
		objects[i].Key = strings.TrimPrefix(objects[i].Key, b.prefix)
	}
	return objects, err
}

func (b below) Walk(ctx context.Context, prefix string, each func(Object) error) error {
	return Walk(ctx, b.s, b.prefix+prefix, func(o Object) error {
		o.Key = strings.TrimPrefix(o.Key, b.prefix)
		return each(o)
	})
}

func (b below) ListVersions(ctx context.Context, prefix string) ([]Version, error) {
	versions, err := b.s.ListVersions(ctx, b.prefix+prefix)
	for i := range versions {
		versions[i].Key = strings.TrimPrefix(versions[i].Key, b.prefix)
	}
	return versions, err
}

func (b below) GrantPut(key string, sums Sums, expires time.Duration) (Grant, error) {
	return b.s.GrantPut(b.prefix+key, sums, expires)
}

func (b below) GrantGet(key, version string, expires time.Duration) (Grant, error) {
	return b.s.GrantGet(b.prefix+key, version, expires)
}
