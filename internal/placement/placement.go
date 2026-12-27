// Package placement is the administrator's placement as the copier and the age reader follow it: each BackupTier names
// a BackupPlan, whose copies each name a BackupSite and a store class, which the site maps to a BackupStore, a bucket
// with its lock. Read lists the cluster-scoped kinds on every pass, so a changed plan takes effect without a restart.
//
// A plan's first copy reads from capture: the worker writes it at the cluster's capture site through the broker's
// grant. Every other copy reads from earlier copies of the plan, the first of its sources that holds the point, and the
// copier writes it with its key of the copy's site; the store's bucket locks it from that write. Sites are names and
// failure domains; nothing here knows a provider.
//
// A plan the runtime cannot follow fails only the tiers that name it, so one wrong plan never stops the other tiers'
// copies; Read fails only when the capture site or the cluster's default tier cannot be resolved.
package placement

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/retention"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Capture is the source of a plan's first copy: the worker's write.
const Capture = "capture"

// Options are what the cluster's configuration adds to the placement.
type Options struct {
	CaptureSite  string // the site the worker writes the capture copy at, the broker's
	DefaultTier  string // the tier of a point whose own tier is gone
	ObjectsClass string // the store class of the objects that points reference, which every point site holds
}

// Store is a BackupStore: one bucket of one backend, where it is and how long it locks every object from its write
// (Days, its default COMPLIANCE lock).
type Store struct {
	Name string
	backend.Spec
}

// Open opens the store with a key.
func (s Store) Open(key store.Credentials) (store.Store, error) {
	st, err := backend.Open(s.Spec, key)
	if err != nil {
		return nil, fmt.Errorf("store %s: %w", s.Name, err)
	}
	return st, nil
}

// Site is a BackupSite with its stores resolved.
type Site struct {
	Name          string
	FailureDomain string
	Online        bool             // false: asynchronous recall
	Stores        map[string]Store // store class => store
	Objects       Store            // the store of Options.ObjectsClass; empty when the site has none
}

// Copy is one copy of a plan.
type Copy struct {
	Name  string
	Site  Site
	Class string
	Store Store
	// From are the copy's sources in order of preference: Capture alone, or earlier copies' names.
	From []string
	// Hops is how many copier writes lie between capture and this copy: 0 for the capture copy.
	Hops int
}

// Captured reports whether the worker writes the copy.
func (c Copy) Captured() bool { return len(c.From) == 1 && c.From[0] == Capture }

// Target is one place a plan keeps its records in.
type Target struct {
	Site  Site
	Class string
	Store Store
}

// Plan is a BackupPlan with its sites and stores resolved; Copies are in the plan's order, each after its sources.
type Plan struct {
	Name            string
	Copies          []Copy
	Records         []Target
	RequiredDomains int
	// Preservation are the classes a person may preserve a point of the plan in.
	Preservation []Preservation
}

// Preservation is one preservation class of a plan; Err says why it cannot be followed, which fails no copy.
type Preservation struct {
	Name string
	Target
	Err error
}

// PreservationClass returns the plan's preservation class of that name.
func (p Plan) PreservationClass(name string) (Preservation, bool) {
	for _, c := range p.Preservation {
		if c.Name == name {
			return c, true
		}
	}
	return Preservation{}, false
}

// Preserves reports whether any followed plan declares a preservation class.
func (p Placement) Preserves() bool {
	return slices.ContainsFunc(p.Plans(), func(plan Plan) bool { return len(plan.Preservation) > 0 })
}

// Copy returns the plan's copy of that name.
func (p Plan) Copy(name string) (Copy, bool) {
	for _, c := range p.Copies {
		if c.Name == name {
			return c, true
		}
	}
	return Copy{}, false
}

// CapturedRecords is the record copy at the capture site, which the platform's restore tests write and the copier
// copies to the plan's other record copies; the first, should the plan name two.
func (p Plan) CapturedRecords(captureSite string) (Target, bool) {
	for _, r := range p.Records {
		if r.Site.Name == captureSite {
			return r, true
		}
	}
	return Target{}, false
}

type tierPlan struct {
	plan Plan
	err  error
}

// Placement is the resolved placement of one pass.
type Placement struct {
	Options
	Sites map[string]Site
	tiers map[string]tierPlan // lower-case tier name => its plan, or why it cannot be followed
}

// PlanOf returns the plan of a point's tier, compared without case (manifests of older versions name tiers in upper
// case). A tier that does not exist falls back to the default tier, and fallback says so; err says why the tier's plan
// cannot be followed.
func (p Placement) PlanOf(tier string) (plan Plan, fallback bool, err error) {
	t, ok := p.tiers[strings.ToLower(tier)]
	if !ok {
		t, fallback = p.tiers[strings.ToLower(p.DefaultTier)], true
	}
	if t.err != nil {
		return Plan{}, fallback, t.err
	}
	return t.plan, fallback, nil
}

// Plans are the plans of the tiers whose plan can be followed, each once, by name.
func (p Placement) Plans() []Plan {
	byName := map[string]Plan{}
	for _, t := range p.tiers {
		if t.err == nil {
			byName[t.plan.Name] = t.plan
		}
	}
	out := make([]Plan, 0, len(byName))
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		out = append(out, byName[name])
	}
	return out
}

// Errors say why the plans of some tiers cannot be followed, sorted, and then why preservation classes of the others
// cannot.
func (p Placement) Errors() []error {
	var out []error
	for _, name := range slices.Sorted(maps.Keys(p.tiers)) {
		if err := p.tiers[name].err; err != nil {
			out = append(out, err)
		}
	}
	for _, plan := range p.Plans() {
		for _, c := range plan.Preservation {
			if c.Err != nil {
				out = append(out, fmt.Errorf("plan %s: preservation class %s: %w", plan.Name, c.Name, c.Err))
			}
		}
	}
	return out
}

// SiteNames are the sites that any followed plan keeps a copy or a record at, and the capture site, sorted.
func (p Placement) SiteNames() []string {
	names := []string{p.CaptureSite}
	for _, t := range p.tiers {
		for _, c := range t.plan.Copies {
			names = append(names, c.Site.Name)
		}
		for _, r := range t.plan.Records {
			names = append(names, r.Site.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// kinds are the placement's kinds, by resource and by kind.
var kinds = map[schema.GroupVersionResource]string{
	api.BackupStores: "BackupStore", api.BackupSites: "BackupSite", api.BackupPlans: "BackupPlan",
	api.RetentionStrategies: "RetentionStrategy", api.BackupTiers: "BackupTier",
}

// Read lists the placement kinds and resolves every tier's plan.
func Read(ctx context.Context, client dynamic.Interface, o Options) (Placement, error) {
	lists := map[schema.GroupVersionResource][]unstructured.Unstructured{}
	for gvr := range kinds {
		l, err := client.Resource(gvr).List(ctx, metav1.ListOptions{})
		if err != nil {
			return Placement{}, fmt.Errorf("list %s: %w", gvr.Resource, err)
		}
		lists[gvr] = l.Items
	}
	return resolveAll(lists, o)
}

// FromObjects resolves the placement from objects as they are rendered, such as a cluster's manifests: those of the
// placement's kinds in the API group, whatever else they hold.
func FromObjects(objects []unstructured.Unstructured, o Options) (Placement, error) {
	lists := map[schema.GroupVersionResource][]unstructured.Unstructured{}
	for _, u := range objects {
		if u.GroupVersionKind().Group != api.Group {
			continue
		}
		for gvr, kind := range kinds {
			if u.GetKind() == kind {
				lists[gvr] = append(lists[gvr], u)
			}
		}
	}
	return resolveAll(lists, o)
}

func resolveAll(lists map[schema.GroupVersionResource][]unstructured.Unstructured, o Options) (Placement, error) {
	if o.CaptureSite == "" || o.DefaultTier == "" || o.ObjectsClass == "" {
		return Placement{}, errors.New("the placement needs the capture site, the default tier and the objects class")
	}
	stores := map[string]storeOrError{}
	for _, u := range lists[api.BackupStores] {
		s, err := readStore(u)
		stores[u.GetName()] = storeOrError{s, err}
	}
	p := Placement{Options: o, Sites: map[string]Site{}, tiers: map[string]tierPlan{}}
	siteErrs := map[string]error{}
	for _, u := range lists[api.BackupSites] {
		s, err := readSite(u, stores, o.ObjectsClass)
		if err != nil {
			siteErrs[u.GetName()] = err
			continue
		}
		p.Sites[s.Name] = s
	}
	if _, ok := p.Sites[o.CaptureSite]; !ok {
		return Placement{}, fmt.Errorf("the capture site %s: %w", o.CaptureSite, siteError(siteErrs[o.CaptureSite], o.CaptureSite))
	}
	plans := map[string]map[string]any{}
	for _, u := range lists[api.BackupPlans] {
		plans[u.GetName()] = u.Object
	}
	strategies := map[string]map[string]any{}
	for _, u := range lists[api.RetentionStrategies] {
		strategies[u.GetName()] = u.Object
	}
	for _, u := range lists[api.BackupTiers] {
		var spec struct {
			Plan      string `json:"planRef"`
			Retention string `json:"retentionRef"`
		}
		var t tierPlan
		if err := api.Decode(u.Object, &spec, "spec"); err != nil {
			t.err = err
		} else {
			t.plan, t.err = p.resolve(spec.Plan, plans, spec.Retention, strategies, siteErrs)
		}
		if t.err != nil {
			t.err = fmt.Errorf("tier %s: %w", u.GetName(), t.err)
		}
		p.tiers[strings.ToLower(u.GetName())] = t
	}
	p.separatePreservation()
	t, ok := p.tiers[strings.ToLower(o.DefaultTier)]
	if !ok {
		return Placement{}, fmt.Errorf("no default tier %s", o.DefaultTier)
	}
	if t.err != nil {
		return Placement{}, fmt.Errorf("the default %w", t.err)
	}
	return p, nil
}

// separatePreservation refuses a preservation class whose bucket a copy, a record or a site's objects store uses: a
// key that may write and read there for preservations would gain those rights on the repository too.
func (p Placement) separatePreservation() {
	type bucket struct{ driver, endpoint, region, name string }
	of := func(s Store) bucket { return bucket{s.Driver, s.Endpoint, s.Region, s.Bucket} }
	used := map[bucket]bool{}
	for _, s := range p.Sites {
		if s.Objects.Bucket != "" {
			used[of(s.Objects)] = true
		}
	}
	for _, t := range p.tiers {
		for _, c := range t.plan.Copies {
			used[of(c.Store)] = true
		}
		for _, r := range t.plan.Records {
			used[of(r.Store)] = true
		}
	}
	// tiers of one plan share its slice, and a plan resolves the same for each of them, its retention apart
	for _, t := range p.tiers {
		for i, c := range t.plan.Preservation {
			if c.Err == nil && used[of(c.Store)] {
				t.plan.Preservation[i].Err = fmt.Errorf("its bucket %s holds copies, records or objects of a plan: a preservation class needs a bucket of its own", c.Store.Bucket)
			}
		}
	}
}

type storeOrError struct {
	store Store
	err   error
}

func siteError(err error, name string) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("no site %s", name)
}

func readStore(u unstructured.Unstructured) (Store, error) {
	var spec struct {
		Backend struct {
			Driver     string `json:"driver"`
			Endpoint   string `json:"endpoint"`
			Region     string `json:"region"`
			Addressing string `json:"addressing"`
			Bucket     string `json:"provisionedBucketRef"`
			Credential string `json:"credential"`
		} `json:"backend"`
		Immutability struct {
			Mode          string `json:"mode"`
			BucketDefault struct {
				Days int `json:"days"`
			} `json:"bucketDefault"`
		} `json:"immutability"`
	}
	if err := api.Decode(u.Object, &spec, "spec"); err != nil {
		return Store{}, fmt.Errorf("store %s: %w", u.GetName(), err)
	}
	b := spec.Backend
	st := Store{Name: u.GetName(), Spec: backend.Spec{Driver: b.Driver, Bucket: b.Bucket, Endpoint: b.Endpoint, Region: b.Region,
		PathStyle: b.Addressing == "path", Days: spec.Immutability.BucketDefault.Days, AccountKey: b.Credential == "accountKey"}}
	if err := backend.Check(st.Spec); err != nil {
		return Store{}, fmt.Errorf("store %s: %w", u.GetName(), err)
	}
	if spec.Immutability.Mode != store.Compliance || st.Days < 1 {
		return Store{}, fmt.Errorf("store %s needs a COMPLIANCE lock of at least a day", u.GetName())
	}
	caps, _ := backend.Capabilities(st.Driver)
	if missing := caps.Missing(store.Compliance); len(missing) > 0 {
		return Store{}, fmt.Errorf("store %s: the %s driver lacks %s, which a store of the platform needs", u.GetName(), st.Driver, strings.Join(missing, ", "))
	}
	return st, nil
}

func readSite(u unstructured.Unstructured, stores map[string]storeOrError, objectsClass string) (Site, error) {
	var spec struct {
		FailureDomain string            `json:"failureDomain"`
		Access        string            `json:"access"`
		Stores        map[string]string `json:"stores"`
	}
	if err := api.Decode(u.Object, &spec, "spec"); err != nil {
		return Site{}, fmt.Errorf("site %s: %w", u.GetName(), err)
	}
	if spec.FailureDomain == "" || len(spec.Stores) == 0 {
		return Site{}, fmt.Errorf("site %s needs a failure domain and its stores", u.GetName())
	}
	s := Site{Name: u.GetName(), FailureDomain: spec.FailureDomain, Online: spec.Access == "online", Stores: map[string]Store{}}
	for class, name := range spec.Stores {
		st, ok := stores[name]
		if !ok {
			return Site{}, fmt.Errorf("site %s: no store %s (class %s)", s.Name, name, class)
		}
		if st.err != nil {
			return Site{}, fmt.Errorf("site %s: %w", s.Name, st.err)
		}
		s.Stores[class] = st.store
	}
	s.Objects = s.Stores[objectsClass]
	return s, nil
}

// planCopy is a copy as a BackupPlan's spec names it.
type planCopy struct {
	Name       string   `json:"name"`
	Site       string   `json:"siteRef"`
	StoreClass string   `json:"storeClass"`
	From       []string `json:"from"`
}

// resolve resolves one tier's plan and checks it against the tier's retention strategy.
func (p Placement) resolve(name string, plans map[string]map[string]any, retentionRef string, strategies map[string]map[string]any, siteErrs map[string]error) (Plan, error) {
	obj, ok := plans[name]
	if !ok {
		return Plan{}, fmt.Errorf("no plan %s", name)
	}
	var spec struct {
		Copies  []planCopy `json:"copies"`
		Records []struct {
			Site       string `json:"siteRef"`
			StoreClass string `json:"storeClass"`
		} `json:"recordCopies"`
		RequiredDomains int `json:"requiredIndependentDomains"`
		Preservation    []struct {
			Name       string `json:"name"`
			Site       string `json:"siteRef"`
			StoreClass string `json:"storeClass"`
		} `json:"preservation"`
	}
	if err := api.Decode(obj, &spec, "spec"); err != nil {
		return Plan{}, fmt.Errorf("plan %s: %w", name, err)
	}
	fail := func(format string, args ...any) (Plan, error) {
		return Plan{}, fmt.Errorf("plan %s: "+format, append([]any{name}, args...)...)
	}
	target := func(site, class string) (Target, error) {
		s, ok := p.Sites[site]
		if !ok {
			return Target{}, siteError(siteErrs[site], site)
		}
		st, ok := s.Stores[class]
		if !ok {
			return Target{}, fmt.Errorf("site %s has no store of class %s", site, class)
		}
		return Target{Site: s, Class: class, Store: st}, nil
	}
	captures := 0
	for _, c := range spec.Copies {
		if slices.Contains(c.From, Capture) {
			captures++
		}
	}
	if captures != 1 {
		return fail("exactly one copy reads from %s, not %d", Capture, captures)
	}
	plan := Plan{Name: name, RequiredDomains: spec.RequiredDomains}
	hops := map[string]int{}
	for i, c := range spec.Copies {
		if c.Name == "" || c.Name == Capture || slices.ContainsFunc(spec.Copies[:i], func(d planCopy) bool { return d.Name == c.Name }) {
			return fail("copy %q is unnamed, reserved or named twice", c.Name)
		}
		t, err := target(c.Site, c.StoreClass)
		if err != nil {
			return fail("copy %s: %w", c.Name, err)
		}
		if !t.Site.Online {
			return fail("copy %s: site %s is an asynchronous-recall site, which takes no copy online", c.Name, c.Site)
		}
		if t.Site.Objects.Bucket == "" {
			return fail("copy %s: site %s has no objects store (class %s) for the objects its points reference", c.Name, c.Site, p.ObjectsClass)
		}
		cp := Copy{Name: c.Name, Site: t.Site, Class: c.StoreClass, Store: t.Store, From: slices.Clone(c.From)}
		switch {
		case slices.Contains(c.From, Capture) && len(c.From) != 1:
			return fail("copy %s reads from %s alone", c.Name, Capture)
		case cp.Captured():
			if c.Site != p.CaptureSite {
				return fail("copy %s reads from %s at site %s, not at the capture site %s", c.Name, Capture, c.Site, p.CaptureSite)
			}
		case len(c.From) == 0:
			return fail("copy %s names no source", c.Name)
		default:
			cp.Hops = -1
			for _, src := range c.From {
				h, ok := hops[src]
				if !ok {
					return fail("copy %s reads from %s, which is no earlier copy", c.Name, src)
				}
				if cp.Hops < 0 || h+1 > cp.Hops {
					cp.Hops = h + 1
				}
			}
		}
		hops[c.Name] = cp.Hops
		plan.Copies = append(plan.Copies, cp)
	}
	for _, r := range spec.Records {
		t, err := target(r.Site, r.StoreClass)
		if err != nil {
			return fail("record copy: %w", err)
		}
		plan.Records = append(plan.Records, t)
	}
	if _, ok := plan.CapturedRecords(p.CaptureSite); !ok {
		return fail("no record copy at the capture site %s, where restore tests write their records", p.CaptureSite)
	}
	domains := map[string]bool{}
	for _, c := range plan.Copies {
		domains[c.Site.FailureDomain] = true
	}
	if len(domains) < plan.RequiredDomains {
		return fail("its copies lie in %d failure domains, fewer than the %d it requires", len(domains), plan.RequiredDomains)
	}
	sobj, ok := strategies[retentionRef]
	if !ok {
		return fail("no retention strategy %s", retentionRef)
	}
	var strategy retention.Strategy
	if err := api.Decode(sobj, &strategy, "spec"); err != nil {
		return fail("retention strategy %s: %w", retentionRef, err)
	}
	for _, c := range spec.Preservation {
		t, err := target(c.Site, c.StoreClass)
		if err == nil && !t.Site.Online {
			err = fmt.Errorf("site %s is an asynchronous-recall site, which takes no copy online", c.Site)
		}
		plan.Preservation = append(plan.Preservation, Preservation{Name: c.Name, Target: t, Err: err})
	}
	// a copy's lock starts at its write, no earlier than the point's consistency cut that its retention counts from
	anchor := time.Date(2000, 1, 31, 0, 0, 0, 0, time.UTC)
	for _, c := range plan.Copies {
		until, err := strategy.Through(c.Name, anchor)
		if err != nil {
			return fail("retention strategy %s: %w", retentionRef, err)
		}
		for i, k := range plan.Preservation {
			if k.Err == nil && !until.Before(anchor.AddDate(0, 0, k.Store.Days)) {
				plan.Preservation[i].Err = fmt.Errorf("store %s locks for %d days, no longer than retention strategy %s keeps copy %s: a preservation class must keep longer",
					k.Store.Name, k.Store.Days, retentionRef, c.Name)
			}
		}
		if until.After(anchor.AddDate(0, 0, c.Store.Days)) {
			return fail("retention strategy %s keeps copy %s longer than store %s locks it (%d days)", retentionRef, c.Name, c.Store.Name, c.Store.Days)
		}
		// a point references objects stored up to the reuse window before it, which the objects store must still lock
		// when the copy's retention ends
		if objects := c.Site.Objects; until.After(anchor.AddDate(0, 0, objects.Days-repository.ReuseDays)) {
			return fail("retention strategy %s keeps copy %s longer than objects store %s locks the objects its points reference (%d days, less the reuse window of %d)",
				retentionRef, c.Name, objects.Name, objects.Days, repository.ReuseDays)
		}
	}
	return plan, nil
}

// PlannedCopy is a copy that a tier's plan names, for a view: its name, site and the site's failure domain.
type PlannedCopy struct {
	Name, Site, FailureDomain string
}

// CopiesOf reads the copies the plan of a tier names (the tier compared without case), each with its site's failure
// domain, as whoever's client it is may read them; it checks nothing of the plan, which Read does.
func CopiesOf(ctx context.Context, client dynamic.Interface, tier string) ([]PlannedCopy, error) {
	tiers, err := client.Resource(api.BackupTiers).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list backuptiers: %w", err)
	}
	planName := ""
	for _, u := range tiers.Items {
		if strings.EqualFold(u.GetName(), tier) {
			planName, _, _ = unstructured.NestedString(u.Object, "spec", "planRef")
		}
	}
	if planName == "" {
		return nil, fmt.Errorf("no tier %s", tier)
	}
	plan, err := client.Resource(api.BackupPlans).Get(ctx, planName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get backupplan %s: %w", planName, err)
	}
	var spec struct {
		Copies []planCopy `json:"copies"`
	}
	if err := api.Decode(plan.Object, &spec, "spec"); err != nil {
		return nil, fmt.Errorf("plan %s: %w", planName, err)
	}
	sites, err := client.Resource(api.BackupSites).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list backupsites: %w", err)
	}
	domains := map[string]string{}
	for _, u := range sites.Items {
		domains[u.GetName()], _, _ = unstructured.NestedString(u.Object, "spec", "failureDomain")
	}
	out := make([]PlannedCopy, 0, len(spec.Copies))
	for _, c := range spec.Copies {
		out = append(out, PlannedCopy{Name: c.Name, Site: c.Site, FailureDomain: domains[c.Site]})
	}
	return out, nil
}
