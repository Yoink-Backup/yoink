package runtimebundle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Stage builds a fresh private OCI image layout from the pinned manifest and its
// verified dependencies. The caller owns the returned directory and its cleanup.
func Stage(ctx context.Context, layout, digest, platform, parent string) (string, error) {
	return privateStage(ctx, layout, digest, platform, parent, stage)
}

func privateStage(ctx context.Context, layout, digest, platform, parent string, write func(context.Context, string, string, string, string) error) (string, error) {
	if _, err := digestHex(digest); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "yoink-runtime-")
	if err != nil {
		return "", err
	}
	if err := write(ctx, layout, digest, platform, dir); err != nil {
		return "", errors.Join(err, os.RemoveAll(dir))
	}
	return dir, nil
}

func stage(ctx context.Context, layout, digest, platform, dir string) error {
	blobs := filepath.Join(dir, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0700); err != nil {
		return err
	}
	image, err := verify(ctx, layout, digest, platform, func(sum string, _ int64) (io.WriteCloser, error) { return openStagedFile(filepath.Join(blobs, sum)) })
	if err != nil {
		return err
	}
	raw, err := imageIndex(image.manifest)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), raw, 0600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "oci-layout"), []byte(layoutMarker), 0600)
}

const layoutMarker = `{"imageLayoutVersion":"1.0.0"}`

func imageIndex(image descriptor) ([]byte, error) {
	index := struct {
		SchemaVersion int          `json:"schemaVersion"`
		Manifests     []descriptor `json:"manifests"`
	}{2, []descriptor{image}}
	return json.Marshal(index)
}

func openStagedFile(path string) (io.WriteCloser, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
}

// StageFile copies a signed kit blob to a file in private staging, hashing the same
// bytes it writes. The caller discards the entire staging directory on failure.
func StageFile(ctx context.Context, layout, digest string, size int64, target string) error {
	root, err := os.OpenRoot(layout)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = readBlob(ctx, root, descriptor{Digest: digest, Size: &size}, false, func(string, int64) (io.WriteCloser, error) { return openStagedFile(target) })
	return err
}
