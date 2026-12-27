package report

import (
	"context"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/retention"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// Facts is what a report is judged on. A read that failed leaves its error beside what it would have filled.
type Facts struct {
	Cluster, Namespace string
	DataSets           []statusview.DataSet
	Restores           []statusview.Restore // the retained ones
	Declared           Declarations
	Points             []archive.RecoveryPoint
	PointsErr          error
	Findings           api.Findings
	FindingsErr        error
	CopyBudget         time.Duration // the caller's, 0 when not said
}

// Declarations are the administrator's placement and retention as the caller may read it. Tiers are keyed by their name
// in lower case, the sites' failure domains by the site's name.
type Declarations struct {
	Tiers         map[string]statusview.Tier
	Plans         map[string]placement.DeclaredPlan
	Domains       map[string]string
	Strategies    map[string]retention.Strategy
	TiersErr      error
	PlansErr      error
	SitesErr      error
	StoresErr     error
	StrategiesErr error
}

func (f Facts) sources() []Source {
	var out []Source
	for _, s := range []struct {
		name string
		err  error
	}{
		{"datasets and restores", nil}, {"backuptiers", f.Declared.TiersErr}, {"backupplans", f.Declared.PlansErr},
		{"backupsites", f.Declared.SitesErr}, {"backupstores", f.Declared.StoresErr}, {"retentionstrategies", f.Declared.StrategiesErr},
		{"recoverypoints", f.PointsErr}, {"age reader findings", f.FindingsErr},
	} {
		source := Source{Name: s.name}
		if s.err != nil {
			source.Error = s.err.Error()
		}
		out = append(out, source)
	}
	return out
}

// Gather reads the facts with the caller's client, and the age reader's findings with findings. It fails only when the
// data sets cannot be listed, without which there is no report; every other failed read is a fact of the report.
func Gather(ctx context.Context, dyn dynamic.Interface, findings func(context.Context) (api.Findings, error), cluster, namespace string) (Facts, error) {
	status, err := statusview.ReadStatus(ctx, dyn, cluster, namespace)
	if err != nil {
		return Facts{}, err
	}
	f := Facts{Cluster: cluster, Namespace: namespace, DataSets: status.DataSets, Restores: status.Restores}
	f.Declared = declarations(ctx, dyn)
	f.Points, f.PointsErr = statusview.ReadRecoveryPoints(ctx, dyn, namespace, "")
	f.Findings, f.FindingsErr = findings(ctx)
	return f, nil
}

func declarations(ctx context.Context, dyn dynamic.Interface) Declarations {
	var d Declarations
	list := func(resource schema.GroupVersionResource, failed *error) []unstructured.Unstructured {
		l, err := dyn.Resource(resource).List(ctx, metav1.ListOptions{})
		if err != nil {
			*failed = err
			return nil
		}
		return l.Items
	}
	// a tier that cannot be decoded exists and declares nothing; a strategy that cannot be decoded is left out
	d.Tiers = map[string]statusview.Tier{}
	for _, u := range list(api.BackupTiers, &d.TiersErr) {
		t, _ := statusview.TierOf(&u) // zero on an error
		d.Tiers[strings.ToLower(u.GetName())] = t
	}
	d.Strategies = map[string]retention.Strategy{}
	for _, u := range list(api.RetentionStrategies, &d.StrategiesErr) {
		var s retention.Strategy
		if api.Decode(u.Object, &s, "spec") == nil {
			d.Strategies[u.GetName()] = s
		}
	}
	plans, sites, stores := list(api.BackupPlans, &d.PlansErr), list(api.BackupSites, &d.SitesErr), list(api.BackupStores, &d.StoresErr)
	d.Domains = map[string]string{}
	for _, u := range sites {
		d.Domains[u.GetName()], _, _ = unstructured.NestedString(u.Object, "spec", "failureDomain")
	}
	declared, err := placement.DeclaredPlans(plans, sites, stores)
	if err != nil {
		d.PlansErr = err
	}
	d.Plans = declared
	return d
}
