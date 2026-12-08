package placement

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/permissions/recorded"
)

func resource(kind, name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/" + api.Version, "kind": kind,
		"metadata": map[string]any{"name": name}, "spec": spec,
	}}
}

func backupStore(name, site string, days int64, addressing string) *unstructured.Unstructured {
	return resource("BackupStore", name, map[string]any{
		"backend": map[string]any{"driver": "s3", "endpoint": "https://s3." + site + ".example.com", "region": site,
			"addressing": addressing, "provisionedBucketRef": "bucket-" + name},
		"immutability": map[string]any{"mechanism": "s3ObjectLock", "mode": "COMPLIANCE", "bucketDefault": map[string]any{"days": days}},
	})
}

func site(name, domain string, stores map[string]any) *unstructured.Unstructured {
	return resource("BackupSite", name, map[string]any{"failureDomain": domain, "access": "online", "stores": stores})
}

func copyOf(name, site, class string, from ...string) map[string]any {
	f := []any{}
	for _, s := range from {
		f = append(f, s)
	}
	return map[string]any{"name": name, "siteRef": site, "storeClass": class, "from": f}
}

func plan(name string, copies ...map[string]any) *unstructured.Unstructured {
	c := []any{}
	for _, x := range copies {
		c = append(c, x)
	}
	return resource("BackupPlan", name, map[string]any{
		"copies":                     c,
		"recordCopies":               []any{map[string]any{"siteRef": "site-a", "storeClass": "r730"}, map[string]any{"siteRef": "site-b", "storeClass": "r730"}},
		"requiredIndependentDomains": int64(2),
	})
}

func tier(name, planRef, retentionRef string) *unstructured.Unstructured {
	return resource("BackupTier", name, map[string]any{"captureEvery": "6h", "planRef": planRef, "retentionRef": retentionRef})
}

func strategy(name, keepFor string, copies ...string) *unstructured.Unstructured {
	c := []any{}
	for _, s := range copies {
		c = append(c, s)
	}
	return resource("RetentionStrategy", name, map[string]any{"engine": "calendar/v1", "windows": []any{
		map[string]any{"select": map[string]any{"everySealedPoint": true}, "keepFor": keepFor, "copies": c},
	}})
}

// fixture is three sites, each with a points (r30), an objects (r60) and a records backupStore (r730), site-c in a failure
// domain of its own and addressed by path; tier t1 copies every point from site-a to site-b and on to site-c.
func fixture() []kruntime.Object {
	objects := []kruntime.Object{}
	for _, s := range []string{"site-a", "site-b", "site-c"} {
		addressing := "virtualHosted"
		if s == "site-c" {
			addressing = "path"
		}
		stores := map[string]any{}
		for class, days := range map[string]int64{"r30": 30, "r60": 60, "r730": 730} {
			name := s + "-" + class
			stores[class] = name
			objects = append(objects, backupStore(name, s, days, addressing))
		}
		objects = append(objects, site(s, "domain-"+s, stores))
	}
	return append(objects,
		plan("three-sites", copyOf("primary", "site-a", "r30", "capture"), copyOf("second", "site-b", "r30", "primary"),
			copyOf("third", "site-c", "r30", "second", "primary")),
		strategy("rolling-30d", "30d", "primary", "second", "third"),
		tier("t1", "three-sites", "rolling-30d"),
	)
}

func read(t *testing.T, objects []kruntime.Object, o Options) (Placement, error) {
	t.Helper()
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		api.BackupTiers: "BackupTierList", api.BackupPlans: "BackupPlanList", api.BackupSites: "BackupSiteList",
		api.BackupStores: "BackupStoreList", api.RetentionStrategies: "RetentionStrategyList",
	}, objects...)
	return Read(context.Background(), placementAPI.Dynamic(client), o)
}

// placementAPI records Read's requests, which the copier's and the age reader's accounts make with the
// role yoink-placement-read.
var placementAPI = recorded.For("", "yoink-placement-read")

// TestMain fails the package on a recorded request yoink-placement-read lacks.
func TestMain(m *testing.M) {
	recorded.Main(m)
}

var options = Options{CaptureSite: "site-a", DefaultTier: "t1", ObjectsClass: "r60"}

// withLocalDefault adds tier t0, one copy at the capture site, as the default, for tests that break t1's plan.
func withLocalDefault(objects []kruntime.Object) ([]kruntime.Object, Options) {
	local := resource("BackupPlan", "local", map[string]any{
		"copies":                     []any{copyOf("primary", "site-a", "r30", "capture")},
		"recordCopies":               []any{map[string]any{"siteRef": "site-a", "storeClass": "r730"}},
		"requiredIndependentDomains": int64(1),
	})
	o := options
	o.DefaultTier = "t0"
	return append(objects, local, tier("t0", "local", "rolling-30d")), o
}

func TestReadResolvesATiersCopiesDownToTheirBuckets(t *testing.T) {
	p, err := read(t, fixture(), options)
	if err != nil {
		t.Fatal(err)
	}
	plan, fallback, err := p.PlanOf("t1")
	if err != nil || fallback || plan.Name != "three-sites" || len(plan.Copies) != 3 || plan.RequiredDomains != 2 {
		t.Fatalf("PlanOf(t1) = %+v, %v, %v", plan, fallback, err)
	}
	third := plan.Copies[2]
	want := Store{Name: "site-c-r30", Spec: backend.Spec{Driver: "s3", Bucket: "bucket-site-c-r30", Endpoint: "https://s3.site-c.example.com", Region: "site-c", PathStyle: true, Days: 30}}
	if third.Name != "third" || third.Site.Name != "site-c" || third.Site.FailureDomain != "domain-site-c" || third.Class != "r30" ||
		third.Store != want || strings.Join(third.From, ",") != "second,primary" || third.Hops != 2 {
		t.Errorf("third copy = %+v", third)
	}
	if first := plan.Copies[0]; !first.Captured() || first.Hops != 0 || first.Store.PathStyle || first.Site.Objects.Days != 60 {
		t.Errorf("capture copy = %+v", first)
	}
	if len(plan.Records) != 2 || plan.Records[1].Site.Name != "site-b" || plan.Records[1].Store.Days != 730 {
		t.Errorf("record copies = %+v", plan.Records)
	}
	if got := strings.Join(p.SiteNames(), ","); got != "site-a,site-b,site-c" {
		t.Errorf("SiteNames = %s", got)
	}
	if r, ok := plan.CapturedRecords("site-a"); !ok || r.Store.Name != "site-a-r730" {
		t.Errorf("CapturedRecords = %+v, %v", r, ok)
	}
	if plans := p.Plans(); len(plans) != 1 || plans[0].Name != "three-sites" || len(p.Errors()) != 0 {
		t.Errorf("Plans = %+v, Errors = %v", plans, p.Errors())
	}
}

// A manifest names its tier as it was when the point was captured; legacy tiers are upper case, and a tier that is gone
// falls back to the cluster's default, so its points keep being copied, and the caller counts them.
func TestPlanOfFoldsCaseAndFallsBackToTheDefaultTier(t *testing.T) {
	p, err := read(t, fixture(), options)
	if err != nil {
		t.Fatal(err)
	}
	if plan, fallback, err := p.PlanOf("T1"); err != nil || fallback || plan.Name != "three-sites" {
		t.Errorf("PlanOf(T1) = %s, %v, %v", plan.Name, fallback, err)
	}
	for _, gone := range []string{"t9", ""} {
		if plan, fallback, err := p.PlanOf(gone); err != nil || !fallback || plan.Name != "three-sites" {
			t.Errorf("PlanOf(%q) = %s, %v, %v; want the default tier's plan", gone, plan.Name, fallback, err)
		}
	}
}

// A plan the runtime cannot follow makes its tiers unusable, never the whole placement: the other tiers keep copying.
func TestAnInvalidPlanFailsOnlyItsTiers(t *testing.T) {
	cases := map[string]struct {
		plan   *unstructured.Unstructured
		reason string
	}{
		"unknown site":     {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-z", "r30", "primary")), "no site site-z"},
		"missing class":    {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-b", "r90", "primary")), "no store of class r90"},
		"later source":     {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-b", "r30", "y"), copyOf("y", "site-c", "r30", "primary")), "reads from y"},
		"two captures":     {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-b", "r30", "capture")), "exactly one copy"},
		"capture away":     {plan("p", copyOf("primary", "site-b", "r30", "capture")), "capture site site-a"},
		"capture and more": {plan("p", copyOf("primary", "site-a", "r30", "capture", "x")), "capture alone"},
		"duplicate":        {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("primary", "site-b", "r30", "primary")), "twice"},
		"kept past lock":   {plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-b", "r30", "primary")), "longer than"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			keep := "30d"
			if name == "kept past lock" {
				keep = "31d"
			}
			objects := append(fixture(), c.plan, strategy("s", keep, "primary", "x", "y"), tier("t2", "p", "s"))
			p, err := read(t, objects, options)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := p.PlanOf("t2"); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("PlanOf(t2) error = %v; want %q", err, c.reason)
			}
			if plan, _, err := p.PlanOf("t1"); err != nil || plan.Name != "three-sites" {
				t.Errorf("the valid tier failed too: %v", err)
			}
			if errs := p.Errors(); len(errs) != 1 || len(p.Plans()) != 1 {
				t.Errorf("Errors = %v, Plans = %d", errs, len(p.Plans()))
			}
		})
	}
}

func TestAPlanKeepsItsRecordsAtTheCaptureSite(t *testing.T) {
	away := resource("BackupPlan", "p", map[string]any{
		"copies":                     []any{copyOf("primary", "site-a", "r30", "capture")},
		"recordCopies":               []any{map[string]any{"siteRef": "site-b", "storeClass": "r730"}},
		"requiredIndependentDomains": int64(1),
	})
	p, err := read(t, append(fixture(), away, tier("t2", "p", "rolling-30d")), options)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.PlanOf("t2"); err == nil || !strings.Contains(err.Error(), "no record copy at the capture site") {
		t.Errorf("PlanOf(t2) error = %v", err)
	}
}

// Every site of a point copy holds the objects that the copy's points reference, so it needs a backupStore of the objects
// class.
func TestAPointSiteNeedsAnObjectsStore(t *testing.T) {
	objects := append(fixture(), site("site-d", "domain-d", map[string]any{"r30": "site-a-r30"}),
		plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-d", "r30", "primary")),
		strategy("s", "30d", "primary", "x"), tier("t2", "p", "s"))
	p, err := read(t, objects, options)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.PlanOf("t2"); err == nil || !strings.Contains(err.Error(), "objects store") {
		t.Errorf("PlanOf(t2) error = %v", err)
	}
}

// A point references objects stored up to repository.ReuseDays before its run, so the objects store at each copy's
// site must lock them for that window and the copy's retention besides: a referenced object never expires before the
// point that needs it.
func TestAnObjectsStoreLocksTheReuseWindowAndTheRetention(t *testing.T) {
	for name, c := range map[string]struct {
		objectDays int64
		keep       string
		refused    bool
	}{
		"60 days hold 30 days of retention": {60, "30d", false},
		"45 days hold 15 days":              {45, "15d", false},
		"45 days do not hold 16 days":       {45, "16d", true},
		"20 days hold no retention":         {20, "1d", true},
	} {
		t.Run(name, func(t *testing.T) {
			objects := append(fixture(), backupStore("site-d-r30", "site-d", 30, "virtualHosted"),
				backupStore("site-d-r60", "site-d", c.objectDays, "virtualHosted"),
				site("site-d", "domain-d", map[string]any{"r30": "site-d-r30", "r60": "site-d-r60"}),
				plan("p", copyOf("primary", "site-a", "r30", "capture"), copyOf("x", "site-d", "r30", "primary")),
				strategy("s", c.keep, "primary", "x"), tier("t2", "p", "s"))
			p, err := read(t, objects, options)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = p.PlanOf("t2")
			if c.refused != (err != nil) || (c.refused && !strings.Contains(err.Error(), "objects store site-d-r60")) {
				t.Errorf("PlanOf(t2) error = %v; refused %v", err, c.refused)
			}
		})
	}
}

func TestReadNeedsTheCaptureSiteAndTheDefaultTier(t *testing.T) {
	for name, o := range map[string]Options{
		"unknown capture site": {CaptureSite: "site-z", DefaultTier: "t1", ObjectsClass: "r60"},
		"no capture site":      {DefaultTier: "t1", ObjectsClass: "r60"},
		"unknown default":      {CaptureSite: "site-a", DefaultTier: "t9", ObjectsClass: "r60"},
		"no objects class":     {CaptureSite: "site-a", DefaultTier: "t1"},
	} {
		if _, err := read(t, fixture(), o); err == nil {
			t.Errorf("%s: Read succeeded", name)
		}
	}
	broken := append(fixture(), plan("p", copyOf("primary", "site-b", "r30", "capture")), tier("t0", "p", "rolling-30d"))
	if _, err := read(t, broken, Options{CaptureSite: "site-a", DefaultTier: "t0", ObjectsClass: "r60"}); err == nil {
		t.Error("Read accepted a default tier whose plan is invalid")
	}
}

func TestAStoreMustBeABucketOfAKnownDriverWithACompliantLock(t *testing.T) {
	for name, mutate := range map[string]func(spec map[string]any){
		"driver":   func(s map[string]any) { s["backend"].(map[string]any)["driver"] = "other" },
		"endpoint": func(s map[string]any) { s["backend"].(map[string]any)["endpoint"] = "https://user@s3.example.com/path" },
		"bucket":   func(s map[string]any) { delete(s["backend"].(map[string]any), "provisionedBucketRef") },
		"mode":     func(s map[string]any) { s["immutability"].(map[string]any)["mode"] = "GOVERNANCE" },
		"days": func(s map[string]any) {
			s["immutability"].(map[string]any)["bucketDefault"] = map[string]any{"days": int64(0)}
		},
	} {
		objects := fixture()
		for _, o := range objects {
			if u := o.(*unstructured.Unstructured); u.GetKind() == "BackupStore" && u.GetName() == "site-b-r30" {
				mutate(u.Object["spec"].(map[string]any))
			}
		}
		objects, o := withLocalDefault(objects)
		p, err := read(t, objects, o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, _, err := p.PlanOf("t1"); err == nil || !strings.Contains(err.Error(), "site-b-r30") {
			t.Errorf("%s: PlanOf(t1) error = %v", name, err)
		}
	}
}

// The copies of one plan may lie on backends of different kinds: here the second site's points on Azure Blob, with an
// account key the store allows.
func TestAPlanMixesBackendKinds(t *testing.T) {
	objects := fixture()
	for _, o := range objects {
		if u := o.(*unstructured.Unstructured); u.GetKind() == "BackupStore" && u.GetName() == "site-b-r30" {
			spec := u.Object["spec"].(map[string]any)
			spec["backend"] = map[string]any{"driver": "azureBlob", "endpoint": "https://account-b.blob.example.com",
				"provisionedBucketRef": "points", "credential": "accountKey"}
			spec["immutability"].(map[string]any)["mechanism"] = "azureVersionImmutability"
		}
	}
	p, err := read(t, objects, options)
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := p.PlanOf("t1")
	if err != nil {
		t.Fatal(err)
	}
	second, _ := plan.Copy("second")
	if second.Store.Driver != "azureBlob" || !second.Store.AccountKey || second.Store.Bucket != "points" || second.Store.Region != "" {
		t.Fatalf("second copy's store = %+v", second.Store)
	}
	if first := plan.Copies[0]; first.Store.Driver != "s3" || first.Store.AccountKey {
		t.Fatalf("capture copy's store = %+v", first.Store)
	}
}

// An asynchronous-recall site cannot take a copy the copier writes online; until it can, a plan copy there is refused.
func TestACopyAtAnArchivalSiteIsRefused(t *testing.T) {
	objects := fixture()
	for _, o := range objects {
		if u := o.(*unstructured.Unstructured); u.GetKind() == "BackupSite" && u.GetName() == "site-c" {
			u.Object["spec"].(map[string]any)["access"] = "asynchronousRecall"
		}
	}
	objects, o := withLocalDefault(objects)
	p, err := read(t, objects, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.PlanOf("t1"); err == nil || !strings.Contains(err.Error(), "asynchronous") {
		t.Errorf("PlanOf(t1) error = %v", err)
	}
}

// A cluster's rendered manifests resolve to the placement the API server's kinds do: the dry run of the copier reads
// them, beside objects of other kinds and groups.
func TestFromObjectsResolvesTheRenderedKinds(t *testing.T) {
	var objects []unstructured.Unstructured
	for _, o := range fixture() {
		objects = append(objects, *o.(*unstructured.Unstructured))
	}
	objects = append(objects,
		unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "x"}}},
		unstructured.Unstructured{Object: map[string]any{"apiVersion": "other.example.com/v1", "kind": "BackupPlan", "metadata": map[string]any{"name": "three-sites"}}},
	)
	p, err := FromObjects(objects, options)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := read(t, fixture(), options)
	if plans := p.Plans(); len(plans) != 1 || len(plans[0].Copies) != 3 || plans[0].Copies[2].Store != want.Plans()[0].Copies[2].Store {
		t.Fatalf("Plans = %+v", plans)
	}
}

// A view reads the copies of a tier's plan with their sites' failure domains, the tier compared without case.
func TestCopiesOfNameATiersPlannedCopies(t *testing.T) {
	client := dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		api.BackupTiers: "BackupTierList", api.BackupPlans: "BackupPlanList", api.BackupSites: "BackupSiteList",
		api.BackupStores: "BackupStoreList", api.RetentionStrategies: "RetentionStrategyList",
	}, fixture()...)
	copies, err := CopiesOf(context.Background(), client, "T1")
	if err != nil || len(copies) != 3 {
		t.Fatalf("%+v %v", copies, err)
	}
	if c := copies[2]; c.Name != "third" || c.Site != "site-c" || c.FailureDomain != "domain-site-c" {
		t.Errorf("third %+v", c)
	}
	if _, err := CopiesOf(context.Background(), client, "gone"); err == nil {
		t.Error("a tier that is gone")
	}
}
