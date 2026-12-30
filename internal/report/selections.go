package report

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// test is what a restore test proves: a point selection and, where a tier rule names one, the site whose copy it reads.
type test struct{ selection, site string }

func (t test) String() string {
	if t.site != "" {
		return t.selection + " at site " + t.site
	}
	return t.selection
}

// newestPoint is the test a tier's rules mean where they name nothing.
var newestPoint = test{selection: api.SelectLatest}

// restoreTest judges the restore test of each point selection, at each site a rule names, apart, so that one that passes
// hides no other's failure or absence: the control is as bad as the worst of them.
func (j judgement) restoreTest() Control {
	var worst Control
	var of []SelectionEvidence
	var names []string
	for _, t := range j.tests() {
		c := j.testOf(t)
		i := slices.IndexFunc(j.d.Schedule.UnavailableRestoreTests, func(u api.UnavailableTest) bool { return test{u.Select, u.Site} == t })
		if i >= 0 {
			u := j.d.Schedule.UnavailableRestoreTests[i]
			if c.Status == NonCompliant {
				c.Reason += fmt.Sprintf("; it cannot be tested now (%s): %s", u.Reason, u.Message)
			} else {
				c = c.end(Insufficient, "it cannot be tested now (%s): %s", u.Reason, u.Message)
			}
		}
		// a test the tier does not ask for counts only when it failed
		if !j.expects(t) && c.Status != NonCompliant {
			continue
		}
		of = append(of, SelectionEvidence{Select: t.selection, Site: t.site, Status: c.Status, Reason: c.Reason,
			LimitSeconds: c.Evidence.LimitSeconds, RestoreTest: c.Evidence.RestoreTest})
		names = append(names, t.String())
		if t != newestPoint {
			c.Reason = t.String() + ": " + c.Reason
		}
		if worst.ID == "" || (c.Status == NonCompliant && worst.Status != NonCompliant) || (c.Status == Insufficient && worst.Status == Compliant) {
			worst = c
		}
	}
	if len(names) == 1 && names[0] == newestPoint.String() {
		return worst
	}
	if worst.Status == Compliant {
		worst.Reason = "the restore tests of " + strings.Join(names, ", ") + " passed in time"
	}
	worst.Evidence.Selections = of
	return worst
}

// selected is what a tier rule tests: the newest point where it names nothing.
func selected(rule statusview.TierTest) []string {
	if len(rule.Select) == 0 {
		return []string{api.SelectLatest}
	}
	return rule.Select
}

// cadences are the coordinator's recorded cadences of the data set's tier.
func (j judgement) cadences() []api.TestCadence {
	return slices.DeleteFunc(slices.Clone(j.d.Schedule.RestoreTestCadences), func(c api.TestCadence) bool { return !strings.EqualFold(c.Tier, j.d.Tier) })
}

// expects says whether the data set's restore tests are to include a test: one the tier's rules or the recorded
// cadences name, or one that cannot run; the newest point's where nothing names any.
func (j judgement) expects(t test) bool {
	named := j.named()
	return slices.Contains(named, t) || (len(named) == 0 && t == newestPoint)
}

func (j judgement) named() []test {
	var out []test
	if t, why := j.tier(j.d.Tier); why == "" {
		for _, rule := range t.RestoreTests {
			for _, selection := range selected(rule) {
				out = append(out, test{selection, rule.Site})
			}
		}
	}
	for _, c := range j.cadences() {
		out = append(out, test{c.Select, c.Site})
	}
	for _, u := range j.d.Schedule.UnavailableRestoreTests {
		out = append(out, test{u.Select, u.Site})
	}
	return out
}

// tests are the newest point's, then every other one that is expected: those of the rules that name no site, then each
// site's, in the order latest, oldest, random and any other selection as it is named.
func (j judgement) tests() []test {
	known := []string{api.SelectLatest, api.SelectOldest, api.SelectRandom}
	rank := func(selection string) int {
		if i := slices.Index(known, selection); i >= 0 {
			return i
		}
		return len(known)
	}
	named := j.named()
	slices.SortStableFunc(named, func(a, b test) int {
		return cmp.Or(cmp.Compare(a.site, b.site), cmp.Compare(rank(a.selection), rank(b.selection)))
	})
	out := []test{newestPoint}
	for _, t := range named {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// recorded says whether a finished restore is a restore test: one without selects is of the newest point.
func recorded(r statusview.FinishedRestore, t test) bool {
	if r.Mode != api.ModeDrill || r.Check != "" || r.Site != t.site {
		return false
	}
	if len(r.Selects) == 0 {
		return t.selection == api.SelectLatest
	}
	return slices.Contains(r.Selects, t.selection)
}

// retained says whether a retained Restore is a restore test of the data set: what the scheduler started it for and
// what it covers, else the newest point's.
func (j judgement) retained(r statusview.Restore, t test) bool {
	if r.Namespace != j.d.Namespace || r.DataSet != j.d.Name || r.Mode != api.ModeDrill || r.ReplacementCheck || r.OlderPoint {
		return false
	}
	if r.Schedule == nil || r.Schedule.Select == "" {
		return t == newestPoint
	}
	return r.Schedule.Site == t.site &&
		(r.Schedule.Select == t.selection || slices.ContainsFunc(r.Schedule.Covers, func(c api.CoveredTest) bool { return c.Select == t.selection }))
}

// testOf judges the restore tests of one point selection at one site.
func (j judgement) testOf(t test) Control {
	c := Control{ID: ControlRestoreTest, Evidence: Evidence{Tier: j.d.Tier}}
	var last *statusview.FinishedRestore
	for i, r := range j.d.Finished {
		if !recorded(r, t) || r.Phase == api.RunStopped {
			continue
		}
		if last == nil || (r.Finished != nil && last.Finished != nil && r.Finished.After(last.Finished.Time)) || r.Finished == nil {
			last = &j.d.Finished[i]
		}
	}
	if last != nil {
		e := &RestoreTestEvidence{Restore: last.Restore, Record: "ConfigMap " + coordinator.RestoreRecordsName(j.d.Namespace, j.d.Name) + " in the platform's journal namespace",
			Phase: last.Phase, Class: last.Class, Point: last.Point, Seconds: last.Seconds, DataAgeSeconds: last.DataAgeSeconds,
			RequestedBy: last.RequestedBy, TargetRemoved: "not recorded"}
		if last.Finished != nil {
			finished := last.Finished.UTC()
			e.Finished = &finished
		}
		if last.Class == "Verified" || last.Class == api.RestoredNothing || (last.Phase == api.Succeeded && j.verified(last.Restore)) {
			e.TargetRemoved = "yes: the platform records this outcome only after it removed the restore test's private target"
		}
		c.Evidence.RestoreTest = e
	}
	// a restore test that did not pass after the last record, such as one whose target cannot be removed
	for _, r := range j.Restores {
		if j.retained(r, t) && r.Stop == nil &&
			(r.Outcome.Status == "False" && r.Outcome.Reason != api.RunStopped || r.Outcome.Reason == api.RestoredNothing) &&
			(last == nil || (last.Finished != nil && r.Created.After(last.Finished.Time))) {
			return c.end(NonCompliant, "restore test %s did not pass (%s)", r.Name, r.Outcome.Reason)
		}
	}
	switch {
	case last == nil:
		return j.untested(c, t)
	case last.Phase == api.Failed:
		return c.end(NonCompliant, "the last restore test, %s, failed", last.Restore)
	case last.Phase != api.Succeeded:
		return c.end(Insufficient, "the last restore test, %s, has the unknown phase %q", last.Restore, last.Phase)
	case last.Class == api.RestoredNothing:
		return c.end(NonCompliant, "the last restore test, %s, restored nothing", last.Restore)
	case last.Class != "Verified" && (last.Class != "" || !j.verified(last.Restore)):
		return c.end(Insufficient, "the record of %s does not show that it restored and verified data", last.Restore)
	case last.Finished == nil || last.Finished.After(j.now.Add(skew)):
		return c.end(Insufficient, "the last restore test, %s, has no time that can be", last.Restore)
	}
	limit, why := j.testLimit(t)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	c.Evidence.LimitSeconds = int64(limit.Seconds())
	since := j.now.Sub(last.Finished.Time)
	if since > limit {
		return c.end(NonCompliant, "the last restore test passed %s ago, more than %s", age(since), age(limit))
	}
	return c.end(Compliant, "restore test %s passed %s ago, within %s", last.Restore, age(since), age(limit))
}

// testLimit is how old the last restore test of a selection at a site may be under the data set's tier, or why none
// says: the cadence the coordinator recorded for it, else the shortest interval of the tier's rules that ask for it.
func (j judgement) testLimit(t test) (time.Duration, string) {
	tier, why := j.tier(j.d.Tier)
	if why != "" {
		return 0, why
	}
	for _, c := range j.cadences() {
		if every, err := api.ParseCadence(c.Every); err == nil && t == (test{c.Select, c.Site}) {
			return late(every), ""
		}
	}
	var every time.Duration
	for _, rule := range tier.RestoreTests {
		if rule.Site == t.site && slices.Contains(selected(rule), t.selection) && (every == 0 || rule.Every < every) {
			every = rule.Every
		}
	}
	if every == 0 {
		return 0, fmt.Sprintf("tier %s declares no restore test, so none says how recent one must be", j.d.Tier)
	}
	return late(every), ""
}

// untested judges a data set without a restore test in its records. It is a violation once one is overdue, except
// where the status may leave out one that ran: it keeps the newest of the drills whatever their end, so a stopped one
// can stand for an older one, and a retained Restore can show a test the status does not hold yet.
func (j judgement) untested(c Control, t test) Control {
	limit, why := j.testLimit(t)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	c.Evidence.LimitSeconds = int64(limit.Seconds())
	switch {
	case slices.ContainsFunc(j.d.Finished, func(r statusview.FinishedRestore) bool { return recorded(r, t) }):
		return c.end(Insufficient, "only stopped restore tests are recorded, and the status may leave out an older one")
	case slices.ContainsFunc(j.Restores, func(r statusview.Restore) bool {
		return j.retained(r, t) && r.Outcome.Status == "True"
	}):
		return c.end(Insufficient, "a retained restore test succeeded that the records do not show")
	case j.d.Created.IsZero() || j.now.Sub(j.d.Created.Time) <= limit:
		return c.end(Insufficient, "no finished restore test is recorded yet, and the first is not overdue")
	}
	return c.end(NonCompliant, "no restore test is recorded, though the data set is older than %s", age(limit))
}
