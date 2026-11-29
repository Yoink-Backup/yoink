package reader

import (
	"errors"
	"maps"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Locations are the sites of the placement's plans and the stores the reader polls at each: every copy's store, every
// record copy's, and each site's objects store, each once. An archive bucket's or a snapshot repository's capture copy
// is polled as that writer's bucket, with the reader's key of its source site; every other store with the reader's key
// of its own site. A source that cannot be resolved is left out and its error returned with the locations; a store
// whose store cannot be opened (a key that cannot be read) stays a target with that error, which its poll reports.
func Locations(p config.Platform, pl placement.Placement, open func(site string, st placement.Store) (store.Store, error)) ([]Location, error) {
	sources, srcErr := p.Sources(pl)
	captures := map[string]config.Source{} // store name => the other writer's bucket it is
	for _, s := range sources {
		captures[s.Capture.Store.Name] = s
	}
	byName := map[string]*Location{}
	have := map[string]bool{} // site/store
	var errs []error
	add := func(site placement.Site, st placement.Store, role Role, keySite string, s config.Source) {
		if have[site.Name+"/"+st.Name] {
			return
		}
		have[site.Name+"/"+st.Name] = true
		c, err := open(keySite, st)
		if err != nil {
			errs = append(errs, err)
		}
		l := byName[site.Name]
		if l == nil {
			l = &Location{Name: site.Name}
			byName[site.Name] = l
		}
		t := Target{Store: st, Role: role, Client: c, Err: err, Archive: s.Archive, Snapshot: s.Snapshot}
		l.Targets = append(l.Targets, t)
	}
	for _, plan := range pl.Plans() {
		for _, cp := range plan.Copies {
			if s, ok := captures[cp.Store.Name]; ok && cp.Captured() {
				role := ArchiveSource
				if s.Snapshot != nil {
					role = SnapshotSource
				}
				add(cp.Site, cp.Store, role, s.KeySite, s)
				continue
			}
			add(cp.Site, cp.Store, Points, cp.Site.Name, config.Source{})
		}
		for _, r := range plan.Records {
			add(r.Site, r.Store, Records, r.Site.Name, config.Source{})
		}
	}
	for _, name := range pl.SiteNames() {
		if site, ok := pl.Sites[name]; ok && byName[name] != nil && site.Objects.Bucket != "" {
			add(site, site.Objects, Objects, name, config.Source{})
		}
	}
	out := make([]Location, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		l := *byName[name]
		for i := range l.Targets {
			if l.Targets[i].Role == Objects {
				l.Objects = &l.Targets[i]
			}
		}
		out = append(out, l)
	}
	return out, errors.Join(append([]error{srcErr}, errs...)...)
}
