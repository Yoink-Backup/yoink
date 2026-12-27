package placement

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// DeclaredPlan is what a BackupPlan declares, for a reader that judges what the repositories hold against it. Unlike
// Read it checks nothing and needs none of the chart's options.
type DeclaredPlan struct {
	RequiredDomains int
	Copies          []DeclaredCopy
	Records         []string // the sites of its record copies
}

// DeclaredCopy is one copy of a plan with the lock of the store it names. Hops is how many copier writes after capture
// it takes to get there; Mode and Days are empty when the store is not among those read.
type DeclaredCopy struct {
	Name, Site string
	Hops       int
	Mode       string
	Days       int
}

// DeclaredPlans reads the plans by name from the listed BackupPlans, BackupSites and BackupStores.
func DeclaredPlans(plans, sites, stores []unstructured.Unstructured) (map[string]DeclaredPlan, error) {
	type lock struct {
		mode string
		days int
	}
	locks := map[string]lock{}
	for _, u := range stores {
		mode, _, _ := unstructured.NestedString(u.Object, "spec", "immutability", "mode")
		days, _, _ := unstructured.NestedInt64(u.Object, "spec", "immutability", "bucketDefault", "days")
		locks[u.GetName()] = lock{mode, int(days)}
	}
	classes := map[string]map[string]string{}
	for _, u := range sites {
		classes[u.GetName()], _, _ = unstructured.NestedStringMap(u.Object, "spec", "stores")
	}
	out := map[string]DeclaredPlan{}
	for _, u := range plans {
		var spec struct {
			Copies  []planCopy `json:"copies"`
			Records []struct {
				Site string `json:"siteRef"`
			} `json:"recordCopies"`
			RequiredDomains int `json:"requiredIndependentDomains"`
		}
		if err := api.Decode(u.Object, &spec, "spec"); err != nil {
			return nil, fmt.Errorf("plan %s: %w", u.GetName(), err)
		}
		p := DeclaredPlan{RequiredDomains: spec.RequiredDomains}
		hops := map[string]int{}
		for _, c := range spec.Copies {
			// a copy reads from capture or from earlier copies, as the CRD requires
			for _, source := range c.From {
				if source != Capture {
					hops[c.Name] = max(hops[c.Name], hops[source]+1)
				}
			}
			l := locks[classes[c.Site][c.StoreClass]]
			p.Copies = append(p.Copies, DeclaredCopy{Name: c.Name, Site: c.Site, Hops: hops[c.Name], Mode: l.mode, Days: l.days})
		}
		for _, r := range spec.Records {
			p.Records = append(p.Records, r.Site)
		}
		out[u.GetName()] = p
	}
	return out, nil
}
