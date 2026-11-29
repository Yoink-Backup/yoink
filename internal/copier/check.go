package copier

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/placement"
)

// Check prints the work the copier plans on a placement, per site, without reading or writing any store: each copy
// with its source, store, bucket and lock, each record copy, and each other writer's bucket whose points it makes. It
// returns why a tier's plan or a source cannot be followed, so a placement that fails no tier fails nothing.
func Check(p config.Platform, pl placement.Placement, out io.Writer) error {
	type line struct{ site, text string }
	var lines []line
	sources, err := p.Sources(pl)
	byPlan := map[string]config.Source{}
	for _, s := range sources {
		byPlan[s.Plan.Name] = s
	}
	for _, plan := range pl.Plans() {
		s, source := byPlan[plan.Name]
		for _, c := range plan.Copies {
			var from string
			switch {
			case source && c.Captured():
				from = fmt.Sprintf("the bucket of %s, read with the key of site %s", s.DataSet, s.KeySite)
			case source && c.Name == s.Made.Name:
				from = fmt.Sprintf("the points of %s, made from its bucket", s.DataSet)
			case c.Captured():
				from = "written by the worker"
			default:
				from = fmt.Sprintf("from %s, %d copier writes after capture", strings.Join(c.From, " or "), c.Hops)
			}
			lines = append(lines, line{c.Site.Name, fmt.Sprintf("plan %s, copy %s: class %s, bucket %s, locked %d days, %s",
				plan.Name, c.Name, c.Class, c.Store.Bucket, c.Store.Days, from)})
		}
		captured, _ := plan.CapturedRecords(pl.CaptureSite)
		for _, r := range plan.Records {
			from := "written by the restore tests"
			if r.Store.Name != captured.Store.Name {
				from = "from " + captured.Store.Bucket
			}
			lines = append(lines, line{r.Site.Name, fmt.Sprintf("plan %s, records: class %s, bucket %s, locked %d days, %s",
				plan.Name, r.Class, r.Store.Bucket, r.Store.Days, from)})
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int { return cmp.Compare(a.site, b.site) })
	for _, l := range lines {
		domain := pl.Sites[l.site].FailureDomain
		fmt.Fprintf(out, "site %s (failure domain %s): %s\n", l.site, domain, l.text)
	}
	errs := append(pl.Errors(), err)
	for _, e := range errs {
		if e != nil {
			fmt.Fprintf(out, "cannot be followed: %v\n", e)
		}
	}
	return errors.Join(errs...)
}
