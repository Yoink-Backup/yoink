package quota_test

import (
	"math"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/quota"
)

const gib = int64(1) << 30

func set(namespace, name string, stored int64) quota.Usage {
	return quota.Usage{Namespace: namespace, Name: name, StoredBytes: stored, ProjectedBytes: stored * 2}
}

func own(u quota.Usage, limit int64, enforcement string) quota.Usage {
	u.Own = &quota.Quota{LimitBytes: limit, Enforcement: enforcement}
	return u
}

// No quota at any level means no limit: nothing applies, nothing binds and nothing is refused.
func TestWithoutAQuotaADataSetIsUnlimited(t *testing.T) {
	got := quota.Resolve(nil, []quota.Usage{set("shop", "orders", 500*gib)})
	a := got.DataSets["shop/orders"]
	if len(a.Scopes) != 0 || a.Binding != -1 || len(a.Refusing) != 0 || len(got.Scopes) != 0 {
		t.Fatalf("%+v", got)
	}
}

// A level without a quota is no limit either: a cluster quota alone applies to every data set, a namespace quota only
// to the namespaces it names, and each counts exactly its own scope's data sets.
func TestEachLevelCountsItsOwnScope(t *testing.T) {
	got := quota.Resolve([]quota.Quota{
		{Name: "everything", Level: quota.Cluster, LimitBytes: 100 * gib},
		{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 50 * gib},
	}, []quota.Usage{set("shop", "orders", 10*gib), set("shop", "carts", 5*gib), set("billing", "ledger", 20*gib)})
	shop := got.DataSets["shop/orders"]
	if len(shop.Scopes) != 2 || shop.Scopes[0].Level != quota.Cluster || shop.Scopes[0].UsedBytes != 35*gib || shop.Scopes[0].DataSets != 3 ||
		shop.Scopes[1].Level != quota.Namespace || shop.Scopes[1].UsedBytes != 15*gib || shop.Scopes[1].ProjectedBytes != 30*gib || shop.Scopes[1].Namespace != "shop" {
		t.Fatalf("shop: %+v", shop)
	}
	billing := got.DataSets["billing/ledger"]
	if len(billing.Scopes) != 1 || billing.Scopes[0].Level != quota.Cluster || billing.Binding != 0 {
		t.Fatalf("billing inherits only the cluster's quota: %+v", billing)
	}
}

func TestScopeTotalsAboveInt64StillRefuseCaptures(t *testing.T) {
	limits := []quota.Quota{
		{Name: "cluster", Level: quota.Cluster, LimitBytes: math.MaxInt64, Enforcement: quota.Refuse},
		{Name: "namespace", Level: quota.Namespace, LimitBytes: math.MaxInt64, Enforcement: quota.Refuse},
	}
	r := quota.Resolve(limits, []quota.Usage{
		{Namespace: "shop", Name: "orders", StoredBytes: math.MaxInt64 - 1, ProjectedBytes: math.MaxInt64 - 2},
		{Namespace: "shop", Name: "carts", StoredBytes: 2, ProjectedBytes: 5},
	})
	for _, scope := range r.Scopes {
		if scope.UsedBytes != math.MaxInt64 || scope.ProjectedBytes != math.MaxInt64 || !scope.Refusing() || scope.DataSets != 2 {
			t.Errorf("scope with overflowing totals: %+v", scope)
		}
	}
	if len(r.DataSets["shop/carts"].Refusing) != 2 || len(r.RefusedNamespaces()) != 2 {
		t.Errorf("refusal lost for an overflowing scope: %+v", r)
	}
}

// The quota with the least room left binds, whatever its level and however large its limit.
func TestTheMostRestrictiveQuotaBinds(t *testing.T) {
	quotas := []quota.Quota{
		{Name: "everything", Level: quota.Cluster, LimitBytes: 1000 * gib},
		{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 100 * gib},
	}
	cases := map[string]struct {
		usage []quota.Usage
		want  string
	}{
		"the data set's own small quota":     {[]quota.Usage{own(set("shop", "orders", 5*gib), 20*gib, ""), set("shop", "carts", 10*gib)}, quota.DataSet},
		"the namespace, nearly full":         {[]quota.Usage{own(set("shop", "orders", 5*gib), 20*gib, ""), set("shop", "carts", 90*gib)}, quota.Namespace},
		"the cluster, filled by another":     {[]quota.Usage{own(set("shop", "orders", 5*gib), 20*gib, ""), set("billing", "ledger", 990*gib)}, quota.Cluster},
		"the namespace without an own quota": {[]quota.Usage{set("shop", "orders", 5*gib)}, quota.Namespace},
		"equal room: the narrower level":     {[]quota.Usage{own(set("shop", "orders", 60*gib), 100*gib, "")}, quota.DataSet},
	}
	for name, c := range cases {
		a := quota.Resolve(quotas, c.usage).DataSets["shop/orders"]
		if a.Binding < 0 || a.Scopes[a.Binding].Level != c.want {
			t.Errorf("%s: %+v binds, want %s", name, a, c.want)
		}
	}
}

// Several quotas of one level apply at once; the level shows its most restrictive.
func TestALevelShowsItsMostRestrictiveQuota(t *testing.T) {
	a := quota.Resolve([]quota.Quota{
		{Name: "default", Level: quota.Namespace, LimitBytes: 50 * gib},
		{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop", "shop"}, LimitBytes: 20 * gib},
	}, []quota.Usage{set("shop", "orders", 5*gib), set("billing", "ledger", 1*gib)})
	shop, billing := a.DataSets["shop/orders"], a.DataSets["billing/ledger"]
	if len(shop.Scopes) != 1 || shop.Scopes[0].Quota != "shop" || shop.Scopes[0].LimitBytes != 20*gib {
		t.Fatalf("shop: %+v", shop)
	}
	if len(billing.Scopes) != 1 || billing.Scopes[0].Quota != "default" || billing.Scopes[0].UsedBytes != 1*gib {
		t.Fatalf("a quota that names no namespace applies to each one on its own: %+v", billing)
	}
}

// A scope warns from 80 % of its limit and is exceeded at the limit.
func TestAScopeWarnsAtEightyPercentAndIsExceededAtItsLimit(t *testing.T) {
	for used, want := range map[int64]string{79: quota.Ok, 80: quota.Warning, 99: quota.Warning, 100: quota.Exceeded, 150: quota.Exceeded} {
		a := quota.Resolve([]quota.Quota{{Name: "q", Level: quota.Cluster, LimitBytes: 100}}, []quota.Usage{set("shop", "orders", used)})
		if got := a.Scopes[0].State; got != want {
			t.Errorf("%d of 100: %s, want %s", used, got, want)
		}
	}
}

func TestWarningAtTheExactByteOfALargeLimit(t *testing.T) {
	const limit = int64(100000000000000003)
	const firstWarning = int64(80000000000000003)
	for used, want := range map[int64]string{firstWarning - 1: quota.Ok, firstWarning: quota.Warning} {
		r := quota.Resolve([]quota.Quota{{Level: quota.Cluster, LimitBytes: limit}}, []quota.Usage{set("shop", "orders", used)})
		if got := r.Scopes[0].State; got != want {
			t.Errorf("%d of %d: %s, want %s", used, limit, got, want)
		}
	}
}

// An exceeded quota refuses nothing by default. Only one whose enforcement is Refuse refuses the captures of the data
// sets in its scope, and the enrollment of new data sets there; a data set's own quota refuses only its own captures.
func TestOnlyAnExceededRefuseQuotaRefuses(t *testing.T) {
	usage := []quota.Usage{own(set("shop", "orders", 30*gib), 10*gib, quota.Refuse), set("shop", "carts", 30*gib), set("billing", "ledger", 1*gib)}
	warn := quota.Resolve([]quota.Quota{{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 50 * gib}}, usage)
	if r := warn.DataSets["shop/carts"].Refusing; len(r) != 0 {
		t.Fatalf("a Warn quota refuses: %+v", r)
	}
	if r := warn.DataSets["shop/orders"].Refusing; len(r) != 1 || r[0].Level != quota.DataSet {
		t.Fatalf("the data set's own Refuse quota: %+v", r)
	}
	if len(warn.RefusedNamespaces()) != 0 {
		t.Fatalf("a data set's own quota refuses no enrollment: %+v", warn.RefusedNamespaces())
	}
	refuse := quota.Resolve([]quota.Quota{{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 50 * gib, Enforcement: quota.Refuse}}, usage)
	if r := refuse.DataSets["shop/carts"].Refusing; len(r) != 1 || r[0].Quota != "shop" {
		t.Fatalf("%+v", r)
	}
	if r := refuse.DataSets["billing/ledger"].Refusing; len(r) != 0 {
		t.Fatalf("another namespace is refused: %+v", r)
	}
	if got := refuse.RefusedNamespaces(); len(got) != 1 || got["shop"].Quota != "shop" {
		t.Fatalf("%+v", got)
	}
	below := quota.Resolve([]quota.Quota{{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 61 * gib, Enforcement: quota.Refuse}}, usage)
	if r := below.DataSets["shop/carts"].Refusing; len(r) != 0 {
		t.Fatalf("a Refuse quota below its limit refuses: %+v", r)
	}
}

// Points the platform did not make count toward no quota, and no quota applies to their data set.
func TestExternalPointsCountTowardNoQuota(t *testing.T) {
	external := set("shop", "orders-snapshots", 900*gib)
	external.External = true
	got := quota.Resolve([]quota.Quota{{Name: "everything", Level: quota.Cluster, LimitBytes: 100 * gib, Enforcement: quota.Refuse}},
		[]quota.Usage{set("shop", "orders", 10*gib), external})
	if s := got.Scopes[0]; s.UsedBytes != 10*gib || s.DataSets != 1 || s.State != quota.Ok {
		t.Fatalf("%+v", s)
	}
	if _, applies := got.DataSets["shop/orders-snapshots"]; applies {
		t.Fatal("a quota applies to an external data set")
	}
}

// A data set's own quota never allows more than its namespace's: both apply, so once the data set has used the
// namespace's room, the namespace's quota binds however large the own one is.
func TestAnOwnQuotaAllowsNothingBeyondTheNamespaces(t *testing.T) {
	quotas := []quota.Quota{{Name: "shop", Level: quota.Namespace, Namespaces: []string{"shop"}, LimitBytes: 50 * gib, Enforcement: quota.Refuse}}
	a := quota.Resolve(quotas, []quota.Usage{own(set("shop", "orders", 50*gib), 80*gib, "")}).DataSets["shop/orders"]
	if a.Scopes[a.Binding].Level != quota.Namespace || len(a.Refusing) != 1 || a.Scopes[1].State != quota.Ok {
		t.Fatalf("%+v", a)
	}
}
