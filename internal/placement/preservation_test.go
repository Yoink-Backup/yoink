package placement_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/placement/placementtest"
)

// preserving is placementtest.Pair with a class keep at region-b, in its own bucket locked for days.
func preserving(days int) placementtest.Spec {
	s := placementtest.Pair()
	s.Sites["region-b"]["keep"] = placementtest.Store{Bucket: "b-keep", Days: days}
	pair := s.Plans["pair"]
	pair.Preservation = []placementtest.Preservation{{Name: "long", Site: "region-b", Class: "keep"}}
	s.Plans["pair"] = pair
	return s
}

func TestAPlansPreservationClassResolvesToItsStore(t *testing.T) {
	pl := placementtest.Read(t, preserving(3650))
	plan, _, err := pl.PlanOf("t2")
	if err != nil {
		t.Fatal(err)
	}
	c, ok := plan.PreservationClass("long")
	if !ok || c.Err != nil || c.Store.Bucket != "b-keep" || c.Store.Days != 3650 || c.Site.Name != "region-b" {
		t.Fatalf("%+v %v", c, ok)
	}
	if !pl.Preserves() || len(pl.Errors()) != 0 {
		t.Fatalf("preserves %v, errors %v", pl.Preserves(), pl.Errors())
	}
	if placementtest.Read(t, placementtest.Pair()).Preserves() {
		t.Fatal("a placement without a class preserves")
	}
}

// A class that cannot be followed fails only itself: the tier's copies run on.
func TestAPreservationClassThatKeepsNoLongerThanTheCopiesOrSharesABucketIsRefused(t *testing.T) {
	short := preserving(1) // the strategy keeps every copy a day
	shared := preserving(3650)
	shared.Sites["region-b"]["keep"] = shared.Sites["region-b"]["r30"]
	absent := preserving(3650)
	delete(absent.Sites["region-b"], "keep")
	for name, c := range map[string]struct {
		spec placementtest.Spec
		want string
	}{
		"a lock no longer than the retention": {short, "longer"},
		"a bucket a copy uses":                {shared, "bucket"},
		"a class the site lacks":              {absent, "no store of class"},
	} {
		t.Run(name, func(t *testing.T) {
			pl, err := placement.Read(context.Background(), placementtest.Client(c.spec), c.spec.Options)
			if err != nil {
				t.Fatal(err)
			}
			plan, _, err := pl.PlanOf("t2")
			if err != nil {
				t.Fatalf("the tier's copies stop: %v", err)
			}
			class, ok := plan.PreservationClass("long")
			if !ok || class.Err == nil || !strings.Contains(class.Err.Error(), c.want) {
				t.Fatalf("%+v", class)
			}
			if len(pl.Errors()) != 1 {
				t.Fatalf("errors %v", pl.Errors())
			}
		})
	}
}

// The audit report judges a plan's copies and records (DeclaredPlans): a preservation class is neither.
func TestAPreservationClassIsNoDeclaredCopy(t *testing.T) {
	object := func(name string, spec map[string]any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name}, "spec": spec}}
	}
	plan := map[string]any{"copies": []any{map[string]any{"name": "local", "siteRef": "a", "storeClass": "r30", "from": []any{"capture"}}}}
	without, err := placement.DeclaredPlans([]unstructured.Unstructured{object("pair", plan)}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan["preservation"] = []any{map[string]any{"name": "long", "siteRef": "b", "storeClass": "keep"}}
	with, err := placement.DeclaredPlans([]unstructured.Unstructured{object("pair", plan)}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(with, without) {
		t.Fatalf("a class changes the declared plan from %+v to %+v", without, with)
	}
}
