package web

import (
	"testing"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

func TestAPointRestoresIntoTheStoreItWasTakenOfOnly(t *testing.T) {
	subject := archive.PointSubject{APIVersion: "db.example/v1", Kind: "Database", Name: "orders"}
	point := archive.RecoveryPoint{Spec: archive.RecoveryPointSpec{
		ID: "sha256:00", DataSet: archive.PointDataSet{Name: "orders", Exists: true},
		Registration: &archive.PointRegistration{DataSetUID: "a", Subject: subject},
	}}
	point.Namespace = "shop"
	registered := &statusview.DataSet{Name: "orders", Namespace: "shop", Binding: &statusview.ProcedureBinding{
		Subject: statusview.ResourceRef{APIVersion: "db.example/v1", Kind: "Database", Name: "orders"}, State: "Registered"}}
	cases := []struct {
		name  string
		point func(archive.RecoveryPoint) archive.RecoveryPoint
		set   *statusview.DataSet
		want  string
	}{
		{"its store's DataSet", nil, registered, ""},
		{"no DataSet", nil, nil, "No DataSet orders exists in shop now. Recreate the store Database orders; its DataSet comes back with it, and this point restores into it."},
		{"no DataSet nor store", func(p archive.RecoveryPoint) archive.RecoveryPoint { p.Spec.Registration = nil; return p }, nil,
			"No DataSet orders exists in shop now, and the point records no store: the console cannot tell which store to recreate."},
		{"no store recorded", func(p archive.RecoveryPoint) archive.RecoveryPoint { p.Spec.Registration = nil; return p }, registered,
			"The point records no store, so the console cannot tell whether the DataSet orders protects the one it was taken of."},
		{"another store", func(p archive.RecoveryPoint) archive.RecoveryPoint {
			r := *p.Spec.Registration
			r.Subject.Name = "orders-old"
			p.Spec.Registration = &r
			return p
		}, registered, "The DataSet orders now protects another store, Database orders; this point is of Database orders-old."},
		{"no ID", func(p archive.RecoveryPoint) archive.RecoveryPoint { p.Spec.ID = ""; return p }, registered,
			"No copy's manifest could be read, so the point has no ID to restore by."},
		{"not registered", nil, &statusview.DataSet{Name: "orders", Namespace: "shop", Binding: &statusview.ProcedureBinding{Subject: registered.Binding.Subject, State: "Pending"}},
			"The DataSet orders is not registered now (Pending): its store may be missing or not ready. This point restores once the DataSet is registered again."},
	}
	for _, c := range cases {
		p := point
		if c.point != nil {
			p = c.point(p)
		}
		if got := whyNoRestore(p, c.set); got != c.want {
			t.Errorf("%s: %q", c.name, got)
		}
	}
}

// A point's copies are its plan's: each copy found names the plan's copy and failure domain of its site, a site the
// plan names without a copy shows as missing, and a copy at a site the plan does not name as unplanned; without the
// plan, no copy is either.
func TestAPointsCopiesFollowThePlanOfItsTier(t *testing.T) {
	p := pointView{Planned: []placement.PlannedCopy{
		{Name: "primary", Site: "region-a", FailureDomain: "domain-1"}, {Name: "remote", Site: "region-b", FailureDomain: "domain-2"},
	}}
	p.Spec.Copies = []archive.PointCopy{
		{Site: "region-a", Bucket: "a-r30", State: repository.CopyVisible},
		{Site: "region-c", Bucket: "c-r30", State: repository.CopyVisible},
	}
	got := p.Copies()
	if len(got) != 3 {
		t.Fatalf("%+v", got)
	}
	if a := got[0]; a.Site != "region-a" || a.Copy != "primary" || a.FailureDomain != "domain-1" || a.State != "Complete" || a.Unplanned {
		t.Errorf("region-a %+v", a)
	}
	if c := got[1]; c.Site != "region-c" || !c.Unplanned || c.State != "Complete" {
		t.Errorf("region-c %+v", c)
	}
	if b := got[2]; b.Site != "region-b" || b.Copy != "remote" || b.State != "Missing" || b.Bucket != "" {
		t.Errorf("region-b %+v", b)
	}
	p.Planned = nil
	for _, c := range p.Copies() {
		if c.Unplanned || c.State == "Missing" {
			t.Errorf("without the plan %+v", c)
		}
	}
}

// A point shows its data bytes beside its index's, so a point whose data lies in chunks never looks empty; a point that
// records none says so.
func TestAPointShowsItsDataBesideItsIndex(t *testing.T) {
	p := pointView{}
	p.Spec.Size, p.Spec.DataBytes = 865792, 2056445884
	if p.Data() != "2.1 GB" || p.Size() != "866 kB" {
		t.Fatalf("data %q, index %q", p.Data(), p.Size())
	}
	if (pointView{}).Data() != "Not recorded" {
		t.Fatalf("a point without data bytes: %q", (pointView{}).Data())
	}
}
