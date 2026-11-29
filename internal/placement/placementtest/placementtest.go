// Package placementtest builds placements for tests: sites whose stores are buckets of a test server, plans of copies
// and the tiers that name them, resolved by placement.Read from a fake API server.
package placementtest

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/placement"
)

// Store is one store of a site: its bucket and lock.
type Store struct {
	Bucket string
	Days   int
}

// Copy is one copy of a plan; From holds placement.Capture for the capture copy.
type Copy struct {
	Name, Site, Class string
	From              []string
}

// Record is one record copy of a plan.
type Record struct{ Site, Class string }

// Plan is a plan with the tiers that name it.
type Plan struct {
	Copies  []Copy
	Records []Record
	Tiers   []string
}

// Spec is a placement: sites (site => class => store, each site its own failure domain unless Domains names one) and
// plans by name. Every store's endpoint is https://s3.<site>.example.com and its region the site.
type Spec struct {
	Options placement.Options
	Sites   map[string]map[string]Store
	Domains map[string]string
	Plans   map[string]Plan
}

// Read resolves the spec as placement.Read does.
func Read(t testing.TB, s Spec) placement.Placement {
	t.Helper()
	p, err := placement.Read(context.Background(), Client(s), s.Options)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Client is a fake API server that serves the spec's kinds.
func Client(s Spec) *dynfake.FakeDynamicClient {
	var objects []kruntime.Object
	for _, u := range Objects(s) {
		objects = append(objects, &u)
	}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(kruntime.NewScheme(), map[schema.GroupVersionResource]string{
		api.BackupTiers: "BackupTierList", api.BackupPlans: "BackupPlanList", api.BackupSites: "BackupSiteList",
		api.BackupStores: "BackupStoreList", api.RetentionStrategies: "RetentionStrategyList",
	}, objects...)
}

// Objects are the spec's objects of the placement kinds, as a chart renders them.
func Objects(s Spec) []unstructured.Unstructured {
	var objects []unstructured.Unstructured
	obj := func(kind, name string, spec map[string]any) {
		objects = append(objects, unstructured.Unstructured{Object: map[string]any{
			"apiVersion": api.Group + "/" + api.Version, "kind": kind, "metadata": map[string]any{"name": name}, "spec": spec,
		}})
	}
	for site, stores := range s.Sites {
		refs := map[string]any{}
		for class, st := range stores {
			name := st.Bucket
			refs[class] = name
			obj("BackupStore", name, map[string]any{
				"backend": map[string]any{"driver": "s3", "endpoint": "https://s3." + site + ".example.com", "region": site,
					"addressing": "path", "provisionedBucketRef": st.Bucket},
				"immutability": map[string]any{"mode": "COMPLIANCE", "bucketDefault": map[string]any{"days": int64(st.Days)}},
			})
		}
		domain := s.Domains[site]
		if domain == "" {
			domain = site
		}
		obj("BackupSite", site, map[string]any{"failureDomain": domain, "access": "online", "stores": refs})
	}
	for name, plan := range s.Plans {
		var copies, records, names []any
		for _, c := range plan.Copies {
			from := []any{}
			for _, f := range c.From {
				from = append(from, f)
			}
			copies = append(copies, map[string]any{"name": c.Name, "siteRef": c.Site, "storeClass": c.Class, "from": from})
			names = append(names, c.Name)
		}
		for _, r := range plan.Records {
			records = append(records, map[string]any{"siteRef": r.Site, "storeClass": r.Class})
		}
		obj("BackupPlan", name, map[string]any{"copies": copies, "recordCopies": records, "requiredIndependentDomains": int64(1)})
		// no window longer than a day, so every store's lock holds it
		obj("RetentionStrategy", name, map[string]any{"engine": "calendar/v1", "windows": []any{
			map[string]any{"select": map[string]any{"everySealedPoint": true}, "keepFor": "1d", "copies": names},
		}})
		for _, tier := range plan.Tiers {
			obj("BackupTier", tier, map[string]any{"captureEvery": "6h", "planRef": name, "retentionRef": name})
		}
	}
	return objects
}

// Stores are one store class's buckets at the two sites of Two and their lock; an empty bucket is no store.
type Stores struct {
	A, B string
	Days int
}

// Two is a two-site placement: sites a (the capture site) and b, each with its stores of the classes given, and the
// default tier t2's plan pair, which copies every point of class r30 from a to b. Points reference objects of class
// r60. The plan keeps its records in class r730, at a and, when it has one, at b.
func Two(a, b string, classes map[string]Stores) Spec {
	sites := map[string]map[string]Store{a: {}, b: {}}
	for class, st := range classes {
		if st.A != "" {
			sites[a][class] = Store{st.A, st.Days}
		}
		if st.B != "" {
			sites[b][class] = Store{st.B, st.Days}
		}
	}
	records := []Record{{a, "r730"}}
	if classes["r730"].B != "" {
		records = append(records, Record{b, "r730"})
	}
	return Spec{
		Options: placement.Options{CaptureSite: a, DefaultTier: "t2", ObjectsClass: "r60"},
		Sites:   sites,
		Plans: map[string]Plan{"pair": {
			Copies: []Copy{
				{Name: "primary", Site: a, Class: "r30", From: []string{placement.Capture}},
				{Name: "remote", Site: b, Class: "r30", From: []string{"primary"}},
			},
			Records: records,
			Tiers:   []string{"t2"},
		}},
	}
}

// Pair is the two-site placement Two of sites region-a and region-b, each with points (r30), objects (r60) and records
// (r730) in buckets a-<class> and b-<class>.
func Pair() Spec {
	return Two("region-a", "region-b", map[string]Stores{
		"r30": {"a-r30", "b-r30", 30}, "r60": {"a-r60", "b-r60", 60}, "r730": {"a-r730", "b-r730", 730},
	})
}

// Source adds another writer's bucket, an archive bucket's or a snapshot repository's, with the plan of its tier,
// named as the tier, to a placement of Two: the bucket is the plan's capture copy "bucket" at the capture site (store
// class <tier>), which copy "remote" at the other site reads from, in its store of class class; made is that store,
// added unless its Bucket is empty (a store the site has already). The plan keeps its records at the capture site's
// r730.
func (s Spec) Source(tier string, bucket Store, class string, made Store) Spec {
	a := s.Options.CaptureSite
	remote := s.Plans["pair"].Copies[1].Site
	s.Sites[a][tier] = bucket
	if made.Bucket != "" {
		s.Sites[remote][class] = made
	}
	s.Plans[tier] = Plan{
		Copies: []Copy{
			{Name: "bucket", Site: a, Class: tier, From: []string{placement.Capture}},
			{Name: "remote", Site: remote, Class: class, From: []string{"bucket"}},
		},
		Records: []Record{{a, "r730"}},
		Tiers:   []string{tier},
	}
	return s
}
