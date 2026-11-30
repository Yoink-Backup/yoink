package copier

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// errUnlockedFirst holds a manifest back because an object it references would be unlocked at the copy's site before
// the manifest's copy: the run's point then has no copy there.
var errUnlockedFirst = errors.New("a referenced object would be unlocked at the copy's site before the manifest")

// copyReferences copies every part of each object a manifest references from the source's site's objects store into
// the copy's site's, with the object's clear description where it has one, and says whether the manifest may follow:
// false while a part is at neither, errUnlockedFirst when a part there would be unlocked before the manifest's copy.
// An object that fails to copy holds the manifest back but not the other objects: failed counts them, and err joins
// their errors.
func (c *Copier) copyReferences(ctx context.Context, cp, from placement.Copy, m *repository.Manifest) (ok bool, failed int, err error) {
	src, err := c.list(ctx, from.Site.Name, from.Site.Objects)
	if err != nil {
		return false, 0, err
	}
	dst, err := c.list(ctx, cp.Site.Name, cp.Site.Objects)
	if err != nil {
		return false, 0, err
	}
	var known map[string]int
	if m.ReferencePartCounts == nil {
		// older manifests name no part counts: another manifest of the data set at the source does
		points, err := c.list(ctx, from.Site.Name, from.Store)
		if err != nil {
			return false, 0, err
		}
		if known, err = c.referenceCounts(ctx, points, m.DataSet); err != nil {
			return false, 0, err
		}
	}
	var keys []string
	for _, id := range m.References {
		dir := m.DataSet.Prefix() + "objects/" + id + "/"
		for _, key := range src.below(dir) {
			// an object's parts; its record serves only a seal's retry in the capture site
			if repository.IsObjectKey(key) && !dst.has(key) {
				keys = append(keys, key)
			}
		}
	}
	errs := make([]error, len(keys))
	each(len(keys), c.copyWorkers(), func(i int) { errs[i] = c.copyObject(ctx, src, dst, keys[i], nil) })
	for _, err := range errs {
		if err != nil {
			failed++
		}
	}
	if failed > 0 {
		return false, failed, errors.Join(errs...)
	}
	// the manifest's copy is locked for its store's days from now, with an hour for its upload
	until := c.now().Add(time.Hour).AddDate(0, 0, cp.Store.Days)
	ok, err = requiredParts(m, known, dst.objects, cp.Site.Objects.Days, until)
	return ok, 0, err
}

// referenceCounts looks up counts for immutable object IDs reused from older manifests of a data set.
func (c *Copier) referenceCounts(ctx context.Context, l *listing, ds repository.DataSet) (map[string]int, error) {
	out := make(map[string]int)
	for key := range l.objects {
		if !strings.HasPrefix(key, ds.Prefix()+"backups/") || !strings.HasSuffix(key, "/"+repository.ManifestName) {
			continue
		}
		m, err := c.manifest(ctx, l, key)
		if err != nil {
			return nil, err
		}
		if m.DataSet != ds {
			return nil, fmt.Errorf("manifest outside its data set")
		}
		m.AddReferenceCounts(out)
	}
	return out, nil
}

// requiredParts says whether every part of each object the manifest references is in the copy's site's objects store
// (stored: when each was written there, by key) and stays locked there, for days from its write, until at least
// until, when the manifest's own copy would be unlocked. A part that would end its lock earlier holds the manifest
// back: a later run stores its object again. Older manifests need a count from another manifest of this data set.
func requiredParts(m *repository.Manifest, known map[string]int, stored map[string]time.Time, days int, until time.Time) (bool, error) {
	for i, id := range m.References {
		if !repository.IsObjectPartName(repository.ObjectPartName(id, 0)) {
			return false, nil
		}
		count, recorded := known[id]
		if m.ReferencePartCounts == nil && recorded && count == 0 {
			return false, fmt.Errorf("conflicting part counts for required shared object %s", id)
		}
		if m.ReferencePartCounts != nil {
			count = m.ReferencePartCounts[i]
		}
		if count == 0 || count > len(stored) {
			return false, nil
		}
		for n := 0; n < count; n++ {
			at, ok := stored[m.DataSet.Prefix()+repository.ObjectPartName(id, n)]
			if !ok {
				return false, nil
			}
			if at.AddDate(0, 0, days).Before(until) {
				return false, errUnlockedFirst
			}
		}
	}
	return true, nil
}
