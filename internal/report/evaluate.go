package report

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/retention"
	"github.com/Yoink-Backup/yoink/internal/statusview"
	"github.com/Yoink-Backup/yoink/internal/store"
)

const (
	// defaultCopyBudget is how long one copier write after capture may take when neither the age reader nor the caller
	// says: the chart's default copier.copyBudgetSeconds.
	defaultCopyBudget = 9000 * time.Second
	// findingsAge is how old the age reader's last poll may be; it polls every few minutes.
	findingsAge = time.Hour
	// skew is how far in the report's future a time may lie before it is no fact.
	skew        = 5 * time.Minute
	maxFindings = 20
)

// late is how old the newest of something due every interval may be: the interval, and a quarter of it but at least an
// hour for the run itself, as the chart's alert on a missing restore test allows.
func late(interval time.Duration) time.Duration { return interval + max(interval/4, time.Hour) }

// Evaluate judges every data set of the facts at now.
func Evaluate(f Facts, now time.Time, program string) Report {
	r := Report{SchemaVersion: SchemaVersion, GeneratedAt: now.UTC(), Cluster: f.Cluster, Program: program,
		Scope: Scope{Namespace: f.Namespace, Inventory: "registeredDataSets"}, DataSets: []DataSet{}, NotAssessed: []Skipped{},
		Sources: f.sources()}
	for _, d := range f.DataSets {
		if d.External {
			r.NotAssessed = append(r.NotAssessed, Skipped{d.Namespace, d.Name, "its points are External: someone else makes and keeps them, and the controls judge the platform's own points"})
			continue
		}
		j := judgement{Facts: f, d: d, now: now}
		set := DataSet{Namespace: d.Namespace, Name: d.Name, Tier: d.Tier, Status: Compliant,
			Controls: []Control{j.registered(), j.freshness(), j.retention(), j.copies(), j.restoreTest()}}
		for _, c := range set.Controls {
			if c.Status == NonCompliant || (c.Status == Insufficient && set.Status == Compliant) {
				set.Status = c.Status
			}
		}
		switch set.Status {
		case Compliant:
			r.Summary.Compliant++
		case NonCompliant:
			r.Summary.NonCompliant++
		default:
			r.Summary.InsufficientData++
		}
		r.DataSets = append(r.DataSets, set)
	}
	r.Summary.NotAssessed = len(r.NotAssessed)
	return r
}

// copyBudget is how long one copier write after capture may take, and who says so.
func (f Facts) copyBudget() (time.Duration, string) {
	switch {
	case f.CopyBudget > 0:
		return f.CopyBudget, "option"
	case f.FindingsErr == nil && f.Findings.CopyBudgetSeconds > 0:
		return time.Duration(f.Findings.CopyBudgetSeconds) * time.Second, "ageReader"
	}
	return defaultCopyBudget, "default"
}

// copyTime is how long a copy that many copier writes after capture may take.
func (j judgement) copyTime(hops int) time.Duration {
	budget, _ := j.Facts.copyBudget()
	return time.Duration(hops) * budget
}

// budgetEvidence puts the copy budget a control was judged with into its evidence.
func (j judgement) budgetEvidence(c *Control) {
	budget, source := j.Facts.copyBudget()
	c.Evidence.CopyBudgetSeconds, c.Evidence.CopyBudgetSource = int64(budget.Seconds()), source
}

type judgement struct {
	Facts
	d   statusview.DataSet
	now time.Time
}

func (c Control) end(s Status, format string, args ...any) Control {
	c.Status, c.Reason = s, fmt.Sprintf(format, args...)
	return c
}

// tier is the tier of that name, compared without case, and why it cannot be had.
func (j judgement) tier(name string) (statusview.Tier, string) {
	switch t, ok := j.Declared.Tiers[strings.ToLower(name)]; {
	case name == "":
		return t, "the data set has no tier"
	case j.Declared.TiersErr != nil:
		return t, "the BackupTiers could not be read"
	case !ok:
		return t, fmt.Sprintf("no readable BackupTier %s", name)
	default:
		return t, ""
	}
}

func (j judgement) plan(t statusview.Tier) (placement.DeclaredPlan, string) {
	p, ok := j.Declared.Plans[t.PlanRef]
	switch {
	case j.Declared.PlansErr != nil:
		return p, "the BackupPlans could not be read"
	case !ok || len(p.Copies) == 0:
		return p, fmt.Sprintf("no readable BackupPlan %q", t.PlanRef)
	}
	return p, ""
}

func (j judgement) registered() Control {
	c := Control{ID: ControlRegistered, Evidence: Evidence{Tier: j.d.Tier}}
	state := "Pending"
	if j.d.Binding != nil {
		state = j.d.Binding.State
	}
	c.Evidence.EnrollmentState = state
	switch {
	case state == "Pending" || state == "":
		return c.end(Insufficient, "the platform has recorded no decision for the DataSet's current generation")
	case state != "Registered":
		return c.end(NonCompliant, "the registration is %s", state)
	case j.d.Tier == "":
		return c.end(NonCompliant, "registered without a tier")
	case j.Declared.TiersErr != nil:
		return c.end(Insufficient, "the BackupTiers could not be read")
	}
	if _, ok := j.Declared.Tiers[strings.ToLower(j.d.Tier)]; !ok {
		return c.end(NonCompliant, "registered under tier %s, which does not exist", j.d.Tier)
	}
	return c.end(Compliant, "registered under tier %s", j.d.Tier)
}

// datedPoint is a point of the data set with the time it was taken.
type datedPoint struct {
	archive.RecoveryPoint
	taken time.Time
}

func (p datedPoint) evidence(now time.Time) *Point {
	return &Point{ID: p.Spec.ID, Run: p.Spec.Run, Taken: p.taken.UTC(), AgeSeconds: int64(now.Sub(p.taken).Seconds())}
}

// points are the data set's points, newest first: those captured for its subject, and apart those whose registration
// cannot be read or whose time is unknown, which may be its own.
func (j judgement) points() (own, unknown []datedPoint) {
	for _, p := range j.Points {
		if p.Namespace != j.d.Namespace || p.Spec.DataSet.Name != j.d.Name {
			continue
		}
		taken, err := repository.RunTime(p.Spec.Run)
		if p.Spec.Started != nil {
			taken, err = p.Spec.Started.Time, nil
		}
		dp := datedPoint{p, taken}
		reg := p.Spec.Registration
		switch {
		case err != nil || taken.After(j.now.Add(skew)) || reg == nil || j.d.Binding == nil:
			unknown = append(unknown, dp)
		case reg.Subject == (archive.PointSubject{APIVersion: j.d.Binding.Subject.APIVersion, Kind: j.d.Binding.Subject.Kind, Name: j.d.Binding.Subject.Name}):
			own = append(own, dp)
		}
	}
	newest := func(a, b datedPoint) int { return b.taken.Compare(a.taken) }
	slices.SortStableFunc(own, newest)
	slices.SortStableFunc(unknown, newest)
	return own, unknown
}

func has(p datedPoint, state string) bool {
	return slices.ContainsFunc(p.Spec.Copies, func(c archive.PointCopy) bool { return c.State == state })
}

func (j judgement) freshness() Control {
	c := Control{ID: ControlFreshness, Evidence: Evidence{Tier: j.d.Tier}}
	t, why := j.tier(j.d.Tier)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	if t.CaptureEvery <= 0 {
		return c.end(Insufficient, "tier %s declares no interval", j.d.Tier)
	}
	limit := late(t.CaptureEvery)
	c.Evidence.LimitSeconds = int64(limit.Seconds())
	if j.pointsUnread(j.d.Namespace) {
		return c.end(Insufficient, "the RecoveryPoints could not be read")
	}
	own, unknown := j.points()
	for _, p := range own {
		if has(p, repository.CopyVisible) {
			c.Evidence.Point = p.evidence(j.now)
			if j.now.Sub(p.taken) <= limit {
				return c.end(Compliant, "the newest complete point is %s old, within %s", age(j.now.Sub(p.taken)), age(limit))
			}
			break
		}
	}
	recent := func(p datedPoint) bool { return p.taken.IsZero() || j.now.Sub(p.taken) <= limit }
	switch {
	case slices.ContainsFunc(unknown, recent):
		return c.end(Insufficient, "a point that may be recent enough has no readable registration or a time that cannot be")
	case slices.ContainsFunc(own, func(p datedPoint) bool { return recent(p) && has(p, repository.CopyUnverified) }):
		return c.end(Insufficient, "a point recent enough has copies that could not be verified")
	case c.Evidence.Point != nil:
		return c.end(NonCompliant, "the newest complete point is %s old, more than %s", age(time.Duration(c.Evidence.Point.AgeSeconds)*time.Second), age(limit))
	case j.d.Created.IsZero() || j.now.Sub(j.d.Created.Time) <= limit:
		return c.end(Insufficient, "no complete point yet, and the first is not overdue")
	}
	return c.end(NonCompliant, "no complete point")
}

// problems collects a control's violations and gaps.
type problems struct {
	violations, gaps []string
}

func (p *problems) violate(format string, args ...any) {
	p.violations = append(p.violations, fmt.Sprintf(format, args...))
}

func (p *problems) gap(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !slices.Contains(p.gaps, s) {
		p.gaps = append(p.gaps, s)
	}
}

func (p problems) end(c Control, format string, args ...any) Control {
	all := append(slices.Clone(p.violations), p.gaps...)
	c.Evidence.Findings = all[:min(len(all), maxFindings)]
	switch {
	case len(p.violations) > 0:
		return c.end(NonCompliant, "%d violations, the first: %s", len(p.violations), p.violations[0])
	case len(p.gaps) > 0:
		return c.end(Insufficient, "%s", p.gaps[0])
	}
	return c.end(Compliant, format, args...)
}

// retention checks that every point still inside a retention window has every copy of its tier's plan, locked at least
// until that window ends, and that the age reader found every object's lock to be its store's.
func (j judgement) retention() Control {
	c := Control{ID: ControlRetention, Evidence: Evidence{Tier: j.d.Tier}}
	t, why := j.tier(j.d.Tier)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	current, why := j.plan(t)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	j.budgetEvidence(&c)
	var p problems
	verified := map[string]bool{}
	if j.pointsUnread(j.d.Namespace) {
		p.gap("the RecoveryPoints could not be read")
	} else {
		own, unknown := j.points()
		if len(unknown) > 0 {
			p.gap("%d points have no readable registration or a time that cannot be", len(unknown))
		}
		for _, point := range own {
			if j.pointLocks(&p, point, verified) {
				c.Evidence.PointsChecked++
			}
		}
	}
	for _, copy := range current.Copies {
		if !verified[copy.Site] {
			p.gap("no point inside a retention window has a verified lock at site %s", copy.Site)
		}
	}
	c.Evidence.Locks = j.siteLocks(&p, current)
	return p.end(c, "%d points inside their retention windows are locked through them, and every lock read is its store's", c.Evidence.PointsChecked)
}

// pointLocks checks one point's copies and says whether a retention window of the point is open; it marks the sites
// whose copy it verified.
func (j judgement) pointLocks(p *problems, point datedPoint, verified map[string]bool) bool {
	name := cmp.Or(point.Spec.Tier, j.d.Tier)
	t, why := j.tier(name)
	if why != "" {
		p.gap("point %s: %s", point.Spec.Run, why)
		return false
	}
	plan, why := j.plan(t)
	if why != "" {
		p.gap("point %s: %s", point.Spec.Run, why)
		return false
	}
	strategy, ok := j.Declared.Strategies[t.RetentionRef]
	if !ok || j.Declared.StrategiesErr != nil {
		p.gap("no readable RetentionStrategy %q", t.RetentionRef)
		return false
	}
	open := false
	for _, want := range plan.Copies {
		until, err := strategy.Through(want.Name, point.taken)
		if err != nil {
			p.gap("RetentionStrategy %s cannot be evaluated: %v", t.RetentionRef, err)
			return false
		}
		if !until.After(j.now) {
			continue // no window of this copy is open
		}
		open = true
		j.copyLock(p, point, want, strategy, until, verified)
	}
	return open
}

func (j judgement) copyLock(p *problems, point datedPoint, want placement.DeclaredCopy, strategy retention.Strategy, until time.Time, verified map[string]bool) {
	switch {
	case j.Declared.StoresErr != nil || j.Declared.SitesErr != nil || want.Mode == "":
		p.gap("the store of copy %s at site %s could not be read", want.Name, want.Site)
	case want.Mode != store.Compliance:
		p.violate("the store of copy %s at site %s does not lock in %s mode", want.Name, want.Site, store.Compliance)
	case until.After(point.taken.AddDate(0, 0, want.Days)):
		p.violate("retention keeps copy %s longer than its store at site %s locks it (%d days)", want.Name, want.Site, want.Days)
	}
	pending := j.now.Sub(point.taken) <= j.copyTime(want.Hops)
	found := false
	for _, have := range point.Spec.Copies {
		if have.Site != want.Site {
			continue
		}
		found = true
		switch {
		case have.State == repository.CopyMissingParts && !pending:
			p.violate("point %s: the copy at site %s misses parts", point.Spec.Run, want.Site)
		case have.State == repository.CopyMissingParts:
		case have.State != repository.CopyVisible || have.LockedUntil == nil:
			p.gap("point %s: the copy at site %s or its lock could not be verified", point.Spec.Run, want.Site)
		case have.LockedUntil.Time.Before(until.Truncate(time.Second)):
			p.violate("point %s: the lock at site %s ends %s, before its retention window on %s", point.Spec.Run, want.Site,
				have.LockedUntil.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339))
		default:
			verified[want.Site] = true
		}
	}
	if !found && !pending {
		p.violate("point %s: no copy at site %s, which its plan keeps", point.Spec.Run, want.Site)
	}
}

// siteLocks judges what the age reader found at the plan's sites. A site of record copies alone may hold nothing of the
// data set, so it needs no finding.
func (j judgement) siteLocks(p *problems, plan placement.DeclaredPlan) []SiteLocks {
	polled := j.Findings.Polled
	switch {
	case j.FindingsErr != nil:
		p.gap("the age reader's findings could not be read")
		return nil
	case polled.IsZero() || j.now.Sub(polled) > findingsAge || polled.After(j.now.Add(skew)):
		p.gap("the age reader's findings are not current (last poll %s)", polled.UTC().Format(time.RFC3339))
		return nil
	}
	var sites []string
	for _, c := range plan.Copies {
		sites = append(sites, c.Site)
	}
	payload := len(sites)
	sites = append(sites, plan.Records...)
	var out []SiteLocks
	for i, site := range sites {
		if slices.Contains(sites[:i], site) {
			continue
		}
		if slices.Contains(j.Findings.Unlisted, site) {
			p.gap("the age reader could not list site %s", site)
		}
		found, ok := j.Findings.DataSets[j.d.Namespace+"/"+j.d.Name][site]
		if !ok {
			if i < payload {
				p.gap("the age reader found nothing of the data set at site %s", site)
			}
			continue
		}
		out = append(out, SiteLocks{Site: site, Polled: polled.UTC(), Wrong: found.Wrong, Unread: found.Unread})
		for _, kind := range reader.Kinds {
			if n, ok := found.Wrong[kind]; !ok {
				p.gap("the age reader counted no %s locks at site %s", kind, site)
			} else if n != 0 {
				p.violate("%d objects at site %s have a wrong lock (%s)", n, site, kind)
			}
		}
		if found.Unread != 0 {
			p.gap("the age reader could not read %d locks at site %s", found.Unread, site)
		}
	}
	return out
}

// holders are the failure domains that hold a complete copy of the point, and those that might: of copies that could
// not be verified, and of copies at sites whose domain is unknown.
func (j judgement) holders(point datedPoint) (held []string, unsure int) {
	for _, c := range point.Spec.Copies {
		domain := j.Declared.Domains[c.Site]
		switch {
		case c.State == repository.CopyVisible && domain != "":
			if !slices.Contains(held, domain) {
				held = append(held, domain)
			}
		case c.State != repository.CopyMissingParts:
			unsure++
		}
	}
	slices.Sort(held)
	return held, unsure
}

// copies judges the newest point; while that one may still be on its way to the plan's copies, the newest older one
// that had the time to arrive.
func (j judgement) copies() Control {
	c := Control{ID: ControlCopies, Evidence: Evidence{Tier: j.d.Tier}}
	t, why := j.tier(j.d.Tier)
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	plan, why := j.plan(t)
	switch {
	case why != "":
		return c.end(Insufficient, "%s", why)
	case plan.RequiredDomains < 1:
		return c.end(Insufficient, "plan %s declares no required number of failure domains", t.PlanRef)
	case j.Declared.SitesErr != nil:
		return c.end(Insufficient, "the BackupSites could not be read")
	case j.pointsUnread(j.d.Namespace):
		return c.end(Insufficient, "the RecoveryPoints could not be read")
	}
	c.Evidence.RequiredDomains = plan.RequiredDomains
	j.budgetEvidence(&c)
	own, unknown := j.points()
	if len(own) == 0 {
		return c.end(Insufficient, "no point to judge")
	}
	hops := 0
	for _, copy := range plan.Copies {
		hops = max(hops, copy.Hops)
	}
	judge := own[0]
	held, unsure := j.holders(judge)
	if len(held) < plan.RequiredDomains && j.now.Sub(judge.taken) <= j.copyTime(hops) {
		older := slices.IndexFunc(own, func(p datedPoint) bool { return j.now.Sub(p.taken) > j.copyTime(hops) })
		if older < 0 {
			return c.end(Insufficient, "every point is still within its copy time")
		}
		judge = own[older]
		held, unsure = j.holders(judge)
	}
	c.Evidence.Point, c.Evidence.Domains = judge.evidence(j.now), held
	newer := func(p datedPoint) bool {
		return p.taken.IsZero() || (p.taken.After(judge.taken) && j.now.Sub(p.taken) > j.copyTime(hops))
	}
	switch {
	case len(held) >= plan.RequiredDomains && slices.ContainsFunc(unknown, newer):
		return c.end(Insufficient, "a point newer than %s, which is complete, has no readable registration or a time that cannot be", judge.Spec.Run)
	case len(held) >= plan.RequiredDomains:
		return c.end(Compliant, "point %s is complete in %d failure domains, %d required", judge.Spec.Run, len(held), plan.RequiredDomains)
	case len(held)+unsure >= plan.RequiredDomains:
		return c.end(Insufficient, "point %s is known complete in %d failure domains of %d required; further copies could not be verified or placed", judge.Spec.Run, len(held), plan.RequiredDomains)
	}
	return c.end(NonCompliant, "point %s is complete in %d failure domains, %d required", judge.Spec.Run, len(held), plan.RequiredDomains)
}

// verified says whether a retained Restore of that name shows that it restored and verified its point.
func (j judgement) verified(name string) bool {
	return slices.ContainsFunc(j.Restores, func(r statusview.Restore) bool {
		return r.Namespace == j.d.Namespace && r.Name == name && r.DataSet == j.d.Name && r.Outcome.Status == "True" && r.Outcome.Reason == "Verified"
	})
}

func (j judgement) restoreTest() Control {
	c := Control{ID: ControlRestoreTest, Evidence: Evidence{Tier: j.d.Tier}}
	var last *statusview.FinishedRestore
	for i, r := range j.d.Finished {
		if r.Mode != api.ModeDrill || r.Check != "" || r.Phase == api.RunStopped {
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
		if r.Namespace == j.d.Namespace && r.DataSet == j.d.Name && r.Mode == api.ModeDrill && !r.ReplacementCheck && r.Stop == nil &&
			(r.Outcome.Status == "False" && r.Outcome.Reason != api.RunStopped || r.Outcome.Reason == api.RestoredNothing) &&
			(last == nil || (last.Finished != nil && r.Created.After(last.Finished.Time))) {
			return c.end(NonCompliant, "restore test %s did not pass (%s)", r.Name, r.Outcome.Reason)
		}
	}
	switch {
	case last == nil:
		return j.untested(c)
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
	limit, why := j.testLimit()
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

// testLimit is how old the last restore test may be under the data set's tier, or why none says.
func (j judgement) testLimit() (time.Duration, string) {
	t, why := j.tier(j.d.Tier)
	if why != "" {
		return 0, why
	}
	if len(t.RestoreTests) == 0 {
		return 0, fmt.Sprintf("tier %s declares no restore test, so none says how recent one must be", j.d.Tier)
	}
	every := t.RestoreTests[0].Every
	for _, rule := range t.RestoreTests {
		every = min(every, rule.Every)
	}
	return late(every), ""
}

// untested judges a data set without a restore test in its records. It is a violation once one is overdue, except
// where the status may leave out one that ran: it keeps the newest of the drills whatever their end, so a stopped one
// can stand for an older one, and a retained Restore can show a test the status does not hold yet.
func (j judgement) untested(c Control) Control {
	limit, why := j.testLimit()
	if why != "" {
		return c.end(Insufficient, "%s", why)
	}
	c.Evidence.LimitSeconds = int64(limit.Seconds())
	switch {
	case slices.ContainsFunc(j.d.Finished, func(r statusview.FinishedRestore) bool { return r.Mode == api.ModeDrill && r.Check == "" }):
		return c.end(Insufficient, "only stopped restore tests are recorded, and the status may leave out an older one")
	case slices.ContainsFunc(j.Restores, func(r statusview.Restore) bool {
		return r.Namespace == j.d.Namespace && r.DataSet == j.d.Name && r.Mode == api.ModeDrill && !r.ReplacementCheck && r.Outcome.Status == "True"
	}):
		return c.end(Insufficient, "a retained restore test succeeded that the records do not show")
	case j.d.Created.IsZero() || j.now.Sub(j.d.Created.Time) <= limit:
		return c.end(Insufficient, "no finished restore test is recorded yet, and the first is not overdue")
	}
	return c.end(NonCompliant, "no restore test is recorded, though the data set is older than %s", age(limit))
}

// age writes a duration to the minute.
func age(d time.Duration) string {
	d = d.Round(time.Minute)
	if d == 0 {
		return "0m"
	}
	if d >= 48*time.Hour {
		return fmt.Sprintf("%dd%dh", d/(24*time.Hour), d%(24*time.Hour)/time.Hour)
	}
	return strings.TrimSuffix(d.String(), "0s")
}
