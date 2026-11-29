package reader

import (
	"errors"
	"maps"
	"slices"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// Locations are the sites of the placement's plans and the stores the reader polls at each: every copy's store, every
// record copy's, and each site's objects store, each once, with the reader's key of its own site. A store whose client
// cannot be made (a key that cannot be read) stays a target with that error, which its poll reports.
func Locations(pl placement.Placement, client func(site string, st placement.Store) (*s3.Client, error)) ([]Location, error) {
	byName := map[string]*Location{}
	have := map[string]bool{} // site/store
	var errs []error
	add := func(site placement.Site, st placement.Store, role Role) {
		if have[site.Name+"/"+st.Name] {
			return
		}
		have[site.Name+"/"+st.Name] = true
		c, err := client(site.Name, st)
		if err != nil {
			errs = append(errs, err)
		}
		l := byName[site.Name]
		if l == nil {
			l = &Location{Name: site.Name}
			byName[site.Name] = l
		}
		l.Targets = append(l.Targets, Target{Store: st, Role: role, Client: c, Err: err})
	}
	for _, plan := range pl.Plans() {
		for _, cp := range plan.Copies {
			add(cp.Site, cp.Store, Points)
		}
		for _, r := range plan.Records {
			add(r.Site, r.Store, Records)
		}
	}
	for _, name := range pl.SiteNames() {
		if site, ok := pl.Sites[name]; ok && byName[name] != nil && site.Objects.Bucket != "" {
			add(site, site.Objects, Objects)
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
	return out, errors.Join(errs...)
}
