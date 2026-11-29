package runtimebundle

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
)

// StageArchive writes a single OCI image archive, suitable for a guest's read-only
// disk, in a new private directory. Each layer passes through storage only once.
func StageArchive(ctx context.Context, layout, digest, platform, parent string) (string, error) {
	return privateStage(ctx, layout, digest, platform, parent, archive)
}

type entryWriter struct{ io.Writer }

func (entryWriter) Close() error { return nil }

func archive(ctx context.Context, layout, digest, platform, dir string) error {
	pending := filepath.Join(dir, "image.partial")
	f, err := os.OpenFile(pending, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	err = writeArchive(ctx, tw, layout, digest, platform)
	if err = errors.Join(err, tw.Close(), f.Close(), ctx.Err()); err != nil {
		return err
	}
	return os.Rename(pending, filepath.Join(dir, "image.tar"))
}

func writeArchive(ctx context.Context, tw *tar.Writer, layout, digest, platform string) error {
	header := func(name string, size int64) error {
		return tw.WriteHeader(&tar.Header{Name: name, Size: size, Typeflag: tar.TypeReg, Mode: 0444})
	}
	seen := map[string]bool{}
	image, err := verify(ctx, layout, digest, platform, func(sum string, size int64) (io.WriteCloser, error) {
		// A manifest may legitimately use a blob more than once. The verifier
		// still checks each descriptor; the archive needs a single copy.
		if seen[sum] {
			return entryWriter{io.Discard}, nil
		}
		seen[sum] = true
		if err := header("blobs/sha256/"+sum, size); err != nil {
			return nil, err
		}
		return entryWriter{tw}, nil
	})
	if err != nil {
		return err
	}
	index, err := imageIndex(image.manifest)
	if err != nil {
		return err
	}
	for _, meta := range []struct {
		name string
		data []byte
	}{{"index.json", index}, {"oci-layout", []byte(layoutMarker)}} {
		if err := header(meta.name, int64(len(meta.data))); err != nil {
			return err
		}
		if _, err := tw.Write(meta.data); err != nil {
			return err
		}
	}
	return nil
}
