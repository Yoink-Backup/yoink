package copier

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/placement"
)

// Check prints the work the copier plans on a placement, per site, without reading or writing any store: each copy
// with its source, store, bucket and lock, and each record copy. It returns why a tier's plan cannot be followed, so a
// placement that fails no tier fails nothing.
func Check(pl placement.Placement, out io.Writer) error {
	type line struct{ site, text string }
	var lines []line
	for _, plan := range pl.Plans() {
		for _, c := range plan.Copies {
			from := "written by the worker"
			if !c.Captured() {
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
	errs := pl.Errors()
	for _, e := range errs {
		fmt.Fprintf(out, "cannot be followed: %v\n", e)
	}
	return errors.Join(errs...)
}
