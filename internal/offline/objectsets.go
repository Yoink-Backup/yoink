package offline

import (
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
// archive holds right after its catalog and the manifest vouches for.

// pointObjectSets reads a point archive's object set indexes from r and checks that together they reference exactly
// the manifest's References; r is read to its end.
func pointObjectSets(r io.Reader, m *repository.Manifest) (map[string]repository.BucketIndex, error) {
	sets, err := repository.ReadObjectSets(r, m.Checks)
	if _, drain := io.Copy(io.Discard, r); err == nil {
		err = drain
	}
	if err != nil {
		return nil, err
	}
	var all []repository.BucketObject
	for _, artifact := range slices.Sorted(maps.Keys(sets)) {
		all = append(all, sets[artifact].Objects...)
	}
	if err := checkIndexParts(all, m); err != nil {
		return nil, err
	}
	return sets, nil
}

// verifyPointObjectSets decrypts the point's archive in memory, then reads and checks every object of its sets.
func verifyPointObjectSets(ctx context.Context, get repository.Getter, sites pointSites, m *repository.Manifest, id *age.X25519Identity) error {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, w, id)
		_ = w.CloseWithError(err)
		done <- err
	}()
	sets, err := pointObjectSets(r, m)
	_ = r.CloseWithError(err)
	if err = errors.Join(err, <-done); err != nil {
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
	return nil
}

// fetchPointObjectSets writes the object sets of the point archive at archivePath into the new directory dir, one
// directory per set. It removes dir on failure.
func fetchPointObjectSets(ctx context.Context, sites pointSites, m *repository.Manifest, archivePath, dir string, id *age.X25519Identity) (int, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, err
	}
	sets, err := pointObjectSets(f, m)
	if err = errors.Join(err, f.Close()); err != nil {
		return 0, err
	}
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
