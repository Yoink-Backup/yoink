package repository

import (
	"fmt"
	"path/filepath"
	"strings"
)

// IndexedObjectPath is the relative filename or directory marker used for an object on disk.
func IndexedObjectPath(o BucketObject, i int, numbered bool) (name string, directory bool) {
	if numbered {
		return fmt.Sprintf("%08d", i+1), false
	}
	return filepath.FromSlash(o.Key), strings.HasSuffix(o.Key, "/") && o.Size == 0
}

// NeedsNumberedPaths detects keys that cannot be represented together as ordinary filesystem paths.
func NeedsNumberedPaths(objects []BucketObject) (bool, error) {
	seen := map[string]bool{} // each object's path, true for an empty directory marker
	var numbered bool
	for _, o := range objects {
		path := filepath.FromSlash(strings.TrimSuffix(o.Key, "/"))
		if !filepath.IsLocal(path) {
			return false, fmt.Errorf("object %s has a key that is no path inside the directory: nothing was written", o.ID)
		}
		path = filepath.Clean(path)
		for component := range strings.SplitSeq(path, string(filepath.Separator)) {
			// Common filesystems limit each filename to 255 bytes. Measure the original spelling.
			if len(component) > 255 {
				numbered = true
				break
			}
		}
		path = strings.ToLower(path) // remain distinct on a case-insensitive file system
		if _, exists := seen[path]; exists || path == "." {
			numbered = true
		}
		seen[path] = strings.HasSuffix(o.Key, "/") && o.Size == 0
	}
	for path := range seen {
		for parent := filepath.Dir(path); parent != "."; parent = filepath.Dir(parent) {
			if directory, exists := seen[parent]; exists && !directory {
				return true, nil
			}
		}
	}
	return numbered, nil
}
