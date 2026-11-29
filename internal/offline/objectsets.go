package offline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/repository"
)

// A procedure point's object sets restore offline beside its archive: each set's objects under its key in the directory
// <run>.objectsets/<artifact>, decrypted and checked against their size and SHA-256 from the set's index, which the
// archive holds right after its catalog and the manifest vouches for. A chunked point's files (repository/chunks.go)
// are read from their chunks into the archive that is written, as point/<path>, so the archive holds them as an
// earlier point's did.

// pointIndexes decrypts a point's archive and reads its object set indexes and its chunk index, and checks that
// together they reference exactly the manifest's References.
func pointIndexes(ctx context.Context, get repository.Getter, m *repository.Manifest, id *age.X25519Identity) (map[string]repository.BucketIndex, *repository.ChunkIndex, error) {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, w, id)
		_ = w.CloseWithError(err)
		done <- err
	}()
	sets, chunks, err := repository.ReadPointIndexes(r, m.Checks)
	if _, drain := io.Copy(io.Discard, r); err == nil {
		err = drain
	}
	_ = r.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
		return nil, nil, err
	}
	var all []repository.BucketObject
	for _, artifact := range slices.Sorted(maps.Keys(sets)) {
		all = append(all, sets[artifact].Objects...)
	}
	if chunks != nil {
		all = append(all, chunks.Objects()...)
	}
	if err := checkIndexParts(all, m); err != nil {
		return nil, nil, err
	}
	return sets, chunks, nil
}

// expandPoint writes a point's archive to w with its chunk index expanded into its files, each chunk read from the
// sites, decrypted and checked.
func expandPoint(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, w io.Writer, id *age.X25519Identity) error {
	r, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, pw, id)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	read := func(ctx context.Context, x *repository.ChunkIndex, i int) ([]byte, error) {
		var b bytes.Buffer
		if err := writeObject(ctx, sites, m.DataSet, x.Chunks[i].Object(), &b, id); err != nil {
			return nil, keyless(err)
		}
		return b.Bytes(), nil
	}
	err := repository.Expand(ctx, r, w, m.Checks, read)
	_ = r.CloseWithError(err)
	return errors.Join(err, <-done)
}

// verifyPoint reads and checks every object of a point's sets and every chunk of its files, writing nothing.
func verifyPoint(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, id *age.X25519Identity) error {
	sets, _, err := pointIndexes(ctx, get, m, id)
	if err != nil {
		return err
	}
	for _, artifact := range slices.Sorted(maps.Keys(sets)) {
		if _, err := needsNumberedPaths(sets[artifact].Objects); err != nil {
			return err
		}
		for _, o := range sets[artifact].Objects {
			if err := writeObject(ctx, sites, m.DataSet, o, io.Discard, id); err != nil {
				return keyless(err)
			}
		}
	}
	if m.Checks[repository.ChunksCheck] == "" {
		return nil
	}
	return expandPoint(ctx, get, sites, m, io.Discard, id)
}

// fetchPointObjectSets writes a point's object sets into the new directory dir, one directory per set. It removes dir
// on failure.
func fetchPointObjectSets(ctx context.Context, sites pointSites, m *repository.Manifest, sets map[string]repository.BucketIndex, dir string, id *age.X25519Identity) (int, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return 0, err
	}
	total := 0
	for _, artifact := range slices.Sorted(maps.Keys(sets)) {
		// keys that collide on disk number the set's files in index order, as a bucket run's do
		n, _, err := writeIndexedObjects(ctx, sites, m.DataSet, sets[artifact].Objects, filepath.Join(dir, artifact), id)
		if err != nil {
			_ = os.RemoveAll(dir)
			return 0, fmt.Errorf("object set %s: %w", artifact, err)
		}
		total += n
	}
	return total, nil
}
