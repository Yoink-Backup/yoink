package offline

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/switchover"
)

// fetch publishes a download only after restore has checked the archive and all
// its referenced objects. Concurrent downloads reuse the first completed copy.
func (r *SwitchoverSteps) fetch(ctx context.Context, e *switchover.Engine, dataSet, run, dir string) (string, error) {
	return r.fetchOf(ctx, e.Bundle().Plan.Spec.Source.Cluster, dataSet, run, dir)
}

// fetchOf is fetch of a point of cluster's data set, for a caller without a run (switchover plan).
func (r *SwitchoverSteps) fetchOf(ctx context.Context, cluster, dataSet, run, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	old, published, err := cachedTar(dir)
	if err != nil || published {
		return old, err
	}
	// Earlier versions downloaded directly into dir. Preserve their selected
	// run even when an interruption left only the beginning of its tar.
	if old != "" {
		id, found := strings.CutPrefix(strings.TrimSuffix(filepath.Base(old), ".tar"), restoreFilePrefix(cluster, dataSet))
		if _, err := repository.RunTime(id); !found || err != nil || (run != "" && run != id) {
			return "", fmt.Errorf("cached point %s does not match %s run %q", old, dataSet, run)
		}
		run = id
		if legacyPointComplete(ctx, old, cluster, dataSet, run) {
			return old, nil
		}
	}
	dest, err := os.MkdirTemp(dir, "download-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dest)
	args := append([]string{dataSet, "--to", dest, "--cluster", cluster}, r.Stores...)
	if run != "" {
		args = append(args, "--run", run)
	}
	if r.Identity != "" {
		args = append(args, "--identity", r.Identity)
	}
	env := *r.Env
	// restore reports extraction instructions for its temporary destination.
	// Report the published path to the switchover operator instead.
	env.Out = io.Discard
	if err := env.restore(ctx, args); err != nil {
		return "", fmt.Errorf("the offline restore of %s: %w", dataSet, err)
	}
	point, err := singleTar(dest)
	if err != nil {
		return "", err
	}
	ready := filepath.Join(dir, "ready")
	if err := os.Rename(dest, ready); err != nil {
		if winner, readErr := singleTar(ready); readErr == nil {
			return winner, nil
		}
		return "", err
	}
	point = filepath.Join(ready, filepath.Base(point))
	fmt.Fprintf(r.Env.Out, "restored %s to %s\n", dataSet, point)
	return point, nil
}

// cachedTar finds a published archive or, for older runs, a flat cache entry
// whose completeness the caller must check before reuse.
func cachedTar(dir string) (path string, published bool, err error) {
	point, err := singleTar(filepath.Join(dir, "ready"))
	if !errors.Is(err, os.ErrNotExist) {
		return point, err == nil, err
	}
	name, err := tarName(dir)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil || name == "" {
		return "", false, err
	}
	return filepath.Join(dir, name), false, nil
}

func singleTar(dir string) (string, error) {
	name, err := tarName(dir)
	if err != nil {
		return "", err
	}
	if name == "" {
		return "", fmt.Errorf("no downloaded point in %s", dir)
	}
	return filepath.Join(dir, name), nil
}

func tarName(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	var name string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasSuffix(entry.Name(), ".tar") {
			if name != "" {
				return "", fmt.Errorf("multiple downloaded points in %s", dir)
			}
			name = entry.Name()
		}
	}
	return name, nil
}

// The old restore closed the verified archive before writing the manifest,
// but could still be writing object sets when interrupted.
func legacyPointComplete(ctx context.Context, path, cluster, dataSet, run string) bool {
	base := strings.TrimSuffix(path, ".tar")
	f, err := os.Open(base + ".manifest.json")
	if err != nil {
		return false
	}
	defer f.Close()
	raw, err := store.ReadLimited(f, repository.MaxManifest)
	if err != nil {
		return false
	}
	m, err := repository.ReadManifest(raw)
	if err != nil || m.Run != run || m.DataSet.Cluster != cluster || m.DataSet.String() != dataSet {
		return false
	}
	checks := map[string]string{}
	for name, digest := range m.Checks {
		if strings.HasPrefix(name, "objectset/") {
			checks[name] = digest
		}
	}
	if len(checks) == 0 {
		return true
	}
	archive, err := os.Open(path)
	if err != nil {
		return false
	}
	defer archive.Close()
	sets, _, err := repository.ReadPointIndexes(archive, checks)
	if err != nil {
		return false
	}
	for name, set := range sets {
		root, err := os.OpenRoot(filepath.Join(base+".objectsets", name))
		if err != nil {
			return false
		}
		ok := completeObjects(ctx, root, set.Objects)
		_ = root.Close()
		if !ok {
			return false
		}
	}
	return true
}

func completeObjects(ctx context.Context, root *os.Root, objects []repository.BucketObject) bool {
	numbered, err := repository.NeedsNumberedPaths(objects)
	if err != nil {
		return false
	}
	for i, o := range objects {
		if ctx.Err() != nil {
			return false
		}
		path, directory := repository.IndexedObjectPath(o, i, numbered)
		if directory {
			entry, err := root.Stat(path)
			if err != nil || !entry.IsDir() {
				return false
			}
			continue
		}
		f, err := root.Open(path)
		if err != nil {
			return false
		}
		hash := sha256.New()
		n, err := io.Copy(hash, f)
		_ = f.Close()
		if err != nil || n != o.Size || fmt.Sprintf("%x", hash.Sum(nil)) != o.SHA256 {
			return false
		}
	}
	return true
}
