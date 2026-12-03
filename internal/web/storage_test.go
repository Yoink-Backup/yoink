package web

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

const gb = int64(1000 * 1000 * 1000)

func measured(ago time.Duration) *metav1.Time {
	t := metav1.NewTime(time.Now().Add(-ago))
	return &t
}

func stored(cluster, namespace, name string, bytes int64, quotas ...statusview.StorageQuota) dataSetRecord {
	return dataSetRecord{Cluster: cluster, DataSet: statusview.DataSet{Namespace: namespace, Name: name,
		Binding: &statusview.ProcedureBinding{State: "Registered"},
		Storage: &statusview.Storage{StoredBytes: bytes, ProjectedBytes: bytes * 2, LogicalBytes: bytes * 3, Measured: measured(time.Minute), Quotas: quotas,
			Locations: []statusview.StorageLocation{
				{Name: "region-a", Repository: "points-a", Class: "Sealed", StoredBytes: bytes / 4, ProjectedBytes: bytes / 2},
				{Name: "region-a", Repository: "objects-a", Class: "Sealed", StoredBytes: bytes / 4, ProjectedBytes: bytes / 2},
				{Name: "region-b", Repository: "points-b", Class: "Sealed", StoredBytes: bytes / 2, ProjectedBytes: bytes},
			}}}}
}

func quotaOf(level, name string, used, limit int64, state string) statusview.StorageQuota {
	return statusview.StorageQuota{Level: level, Name: name, UsedBytes: used, LimitBytes: limit, ProjectedBytes: used, Enforcement: "Warn", State: state}
}

// A quota's bar takes a colour only when a person should act: none while its scope is within its limit, amber when it
// is nearly full or projected over its limit, red once it is exceeded. A quota that refuses says what it stops and
// that nothing is deleted.
func TestAQuotaNamedAfterItsLevelIsNamedOnce(t *testing.T) {
	for name, want := range map[string]string{"cluster": "Cluster quota", "Cluster": "Cluster quota", "": "Cluster quota", "everything": "Cluster quota everything"} {
		if got := newQuotaBar(statusview.StorageQuota{Level: "Cluster", Name: name}, "").Title; got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
	if got := newQuotaBar(statusview.StorageQuota{Level: "Namespace", Name: "shop"}, "shop").Title; got != "Namespace quota shop" {
		t.Errorf("a namespace's quota: %q", got)
	}
}

func TestQuotaBarShowsTheExactWholePercentage(t *testing.T) {
	for _, tt := range []struct {
		used, limit int64
		percent     int
		share       string
	}{
		{29, 100, 29, "29 %"},
		{299, 1000, 29, "29 %"},
		{math.MaxInt64 - 1, math.MaxInt64, 99, "99 %"},
		{math.MaxInt64, 1, 100, "922337203685477580700 %"},
		{1, 0, 100, "100 %"},
		{0, 0, 0, "0 %"},
	} {
		b := newQuotaBar(quotaOf("DataSet", "", tt.used, tt.limit, "Ok"), "shop")
		if b.Percent != tt.percent || b.Share != tt.share {
			t.Errorf("%d of %d: meter %d, label %q", tt.used, tt.limit, b.Percent, b.Share)
		}
	}
}

func TestAQuotaBarIsNeutralUnlessAPersonShouldAct(t *testing.T) {
	within := newQuotaBar(quotaOf("Cluster", "everything", 10*gb, 100*gb, "Ok"), "shop")
	if within.Tone != "off" || within.State != "Within its limit" || within.Percent != 10 || within.Means() != "" || within.Title != "Cluster quota everything" {
		t.Errorf("within: %+v", within)
	}
	nearly := newQuotaBar(quotaOf("Namespace", "shop", 85*gb, 100*gb, "Warning"), "shop")
	if nearly.Tone != "warn" || nearly.State != "Nearly full" || nearly.Share != "85 %" || !strings.Contains(nearly.Means(), "Backups go on") {
		t.Errorf("nearly full: %+v", nearly)
	}
	over := newQuotaBar(quotaOf("DataSet", "", 130*gb, 100*gb, "Exceeded"), "shop")
	if over.Tone != "fail" || over.Percent != 100 || over.Share != "130 %" || over.Refusing || !strings.Contains(over.Means(), "only reports") || over.Title != "Its own quota" {
		t.Errorf("exceeded: %+v", over)
	}
	refusing := quotaOf("Namespace", "shop", 130*gb, 100*gb, "Exceeded")
	refusing.Enforcement = "Refuse"
	if b := newQuotaBar(refusing, "shop"); !b.Refusing || !strings.Contains(b.Means(), "refuses new backups of every data set of namespace shop") || !strings.Contains(b.Means(), "Nothing is deleted") {
		t.Errorf("refusing: %+v %s", b, b.Means())
	}
	growing := quotaOf("Cluster", "everything", 10*gb, 100*gb, "Ok")
	growing.ProjectedBytes = 140 * gb
	if b := newQuotaBar(growing, "shop"); b.Tone != "warn" || !b.Forecast || b.State != "Projected to be exceeded" || !strings.Contains(b.Means(), "140 GB") {
		t.Errorf("projected: %+v", b)
	}
}

// A list sums what its data sets hold per cluster, site and repository. A scope's quota shows once, the cluster's
// always; a namespace's or a data set's own only on its namespace's list or when a person should look at it.
func TestAListSumsItsDataSetsStoragePerClusterAndLocation(t *testing.T) {
	cluster := quotaOf("Cluster", "everything", 30*gb, 1000*gb, "Ok")
	shop := quotaOf("Namespace", "shop", 30*gb, 100*gb, "Ok")
	own := quotaOf("DataSet", "", 20*gb, 22*gb, "Warning")
	records := dataSetRecords{
		stored("east", "shop", "orders", 20*gb, cluster, shop, own),
		stored("east", "shop", "carts", 10*gb, cluster, shop),
		{Cluster: "east", DataSet: statusview.DataSet{Namespace: "shop", Name: "new"}},
		stored("west", "billing", "ledger", 8*gb),
	}
	fleet := storageSummary(records, "")
	if len(fleet) != 2 || fleet[0].Cluster != "east" || fleet[1].Cluster != "west" {
		t.Fatalf("%+v", fleet)
	}
	east := fleet[0]
	if east.Stored != "30 GB" || east.Projected != "60 GB" || east.DataSets != 2 || east.Unmeasured != 1 || east.Unlimited {
		t.Errorf("east: %+v", east)
	}
	if len(east.Sites) != 2 || east.Sites[0].Site != "region-a" || east.Sites[0].Stored != "15 GB" || len(east.Sites[0].Places) != 2 ||
		east.Sites[0].Places[0].Repository != "objects-a" || east.Sites[0].Places[0].Stored != "7.5 GB" || east.Sites[1].Stored != "15 GB" || east.Sites[0].Projected != "30 GB" {
		t.Errorf("east's sites: %+v", east.Sites)
	}
	if len(east.Quotas) != 2 || east.Quotas[0].Level != "Cluster" || east.Quotas[1].Level != "DataSet" || east.Quotas[1].Title != "Own quota of shop/orders" || !east.NeedsAction() {
		t.Errorf("the fleet's list shows the cluster's quota and the one that needs a person: %+v", east.Quotas)
	}
	if west := fleet[1]; !west.Unlimited || west.NeedsAction() || len(west.Quotas) != 0 {
		t.Errorf("west has no quota: %+v", west)
	}
	namespace := storageSummary(records[:3], "shop")[0]
	if len(namespace.Quotas) != 3 || namespace.Quotas[1].Title != "Namespace quota shop" {
		t.Errorf("a namespace's list shows its namespace's quota too: %+v", namespace.Quotas)
	}
}

func TestConsoleStorageSumsStayWithinTheStatusCounterRange(t *testing.T) {
	r := stored("east", "shop", "orders", 0)
	r.Storage.StoredBytes, r.Storage.ProjectedBytes = math.MaxInt64, math.MaxInt64
	r.Storage.Locations = []statusview.StorageLocation{
		{Name: "east", Repository: "points", StoredBytes: math.MaxInt64, ProjectedBytes: math.MaxInt64},
		{Name: "east", Repository: "objects", StoredBytes: 1, ProjectedBytes: 1},
		{Name: "east", Class: "External", StoredBytes: math.MaxInt64},
		{Name: "west", Class: "External", StoredBytes: 1},
	}
	want := api.ByteSize(math.MaxInt64)
	dataset := r.StorageView()
	if dataset.Sites[0].Stored != want || dataset.Sites[0].Projected != want || dataset.External != want {
		t.Errorf("dataset site and external totals: %+v", dataset)
	}
	second := r
	second.Name = "carts"
	c := storageSummary(dataSetRecords{r, second}, "")[0]
	if c.Stored != want || c.Projected != want || c.External != want || c.Sites[0].Stored != want ||
		c.Sites[0].Projected != want || c.Sites[0].Places[1].Stored != want || c.Sites[0].Places[1].Projected != want {
		t.Errorf("cluster, site and repository totals: %+v", c)
	}
}

// Points the platform did not make show under their own location and are not part of the stored bytes.
func TestExternalPointsShowUnderTheirOwnLocation(t *testing.T) {
	r := stored("east", "shop", "orders", 20*gb)
	r.Storage.Locations = append(r.Storage.Locations, statusview.StorageLocation{Name: "region-a", Class: "External", StoredBytes: 900 * gb})
	v := r.StorageView()
	if v.Stored != "20 GB" || v.External != "900 GB" || len(v.Sites) != 3 || !v.Sites[2].External || v.Sites[2].Site != "region-a" || v.Sites[2].Stored != "900 GB" {
		t.Fatalf("%+v", v)
	}
	if s := storageSummary(dataSetRecords{r}, "")[0]; s.Stored != "20 GB" || s.External != "900 GB" {
		t.Fatalf("%+v", s)
	}
}

// A data set whose backups a quota refuses is failed, in the list's order and tiles too, and its state says which
// quota in the platform's words; sizes measured too long ago are marked.
func TestADataSetWhoseBackupsAreRefusedIsFailed(t *testing.T) {
	r := stored("east", "shop", "orders", 130*gb, quotaOf("Namespace", "shop", 130*gb, 100*gb, "Exceeded"))
	r.Storage.Quotas[0].Enforcement, r.Storage.Quotas[0].Binding = "Refuse", true
	r.Storage.CaptureRefused = "namespace shop's quota shop is exceeded (130 GB of 100 GB stored) and refuses new backups. Nothing is deleted."
	r.Health = assessHealth(r.DataSet, procedureEvidence{}, time.Now())
	if !r.Health.Failed || r.Health.Rank() != 0 {
		t.Fatalf("%+v", r.Health)
	}
	state := r.State()
	if state.Label != "Backups refused" || state.Tone != "fail" || state.StatusKey() != "fail" || !strings.HasPrefix(state.Sentence, "Namespace shop's quota shop is exceeded") {
		t.Fatalf("%+v", state)
	}
	if b := r.BindingQuota(); b == nil || b.Tone != "fail" || b.Share != "130 %" {
		t.Fatalf("%+v", b)
	}
	r.Storage.Measured = measured(4 * time.Hour)
	if !r.StorageView().Stale {
		t.Fatal("sizes of four hours ago are not marked")
	}
	if (dataSetRecord{DataSet: statusview.DataSet{Binding: &statusview.ProcedureBinding{}}}).StorageView().Recorded {
		t.Fatal("a data set without sizes shows some")
	}
}

// A point's stored size is the sum of its copies that were measured; a copy says what its site holds for it and for it
// alone.
func TestAPointShowsWhatItCapturedAndWhatEachCopyStores(t *testing.T) {
	unique := int64(40 * 1000 * 1000)
	p := pointView{}
	p.Spec.LogicalBytes, p.Spec.StoredBytes = 7*gb, 2*gb
	p.Spec.Copies = []archive.PointCopy{
		{Site: "region-a", State: "Visible", Size: &archive.PointCopySize{StoredBytes: 2 * gb, OwnBytes: 1000, ReferencedBytes: 2*gb - 1000, UniqueBytes: &unique}},
		{Site: "region-b", State: "Unverified"},
	}
	if p.Captured() != "7.0 GB" || p.Stored() != "2.0 GB" || !p.StoredPartial() || !p.Shares() {
		t.Fatalf("captured %q, stored %q, partial %v", p.Captured(), p.Stored(), p.StoredPartial())
	}
	copies := p.Copies()
	if copies[0].Stored != "2.0 GB" || copies[0].Unique != "40 MB" || copies[1].Stored != "" || copies[1].Unique != "" {
		t.Fatalf("%+v", copies)
	}
	if (pointView{}).Stored() != "Not measured" || (pointView{}).Captured() != "Not recorded" {
		t.Fatal("a point without sizes shows some")
	}
}

// The storage templates render: a data set's card with its places, its quotas and the binding one, and a list's
// summary, open when a quota needs a person.
func TestTheStorageTemplatesRender(t *testing.T) {
	display := pages(place{})
	r := stored("east", "shop", "orders", 20*gb, quotaOf("Cluster", "everything", 30*gb, 1000*gb, "Ok"), quotaOf("Namespace", "shop", 90*gb, 100*gb, "Warning"))
	r.Storage.Quotas[1].Binding = true
	var out bytes.Buffer
	if err := display.ExecuteTemplate(&out, "dataset-storage", r.StorageView()); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="storage"`, "20 GB", "<code>points-a</code>", `class="quota warn" data-binding`, `class="quota off"`, "Namespace quota shop", ">binds<", "90 GB of 100 GB · 90 %", `value="90"`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the data set's storage lacks %s:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := display.ExecuteTemplate(&out, "storage-summary", storageSummary(dataSetRecords{r}, "shop")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`data-key="storage-east"`, " open>", "Storage · east", "20 GB stored", "Namespace quota shop: Nearly full"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the summary lacks %s:\n%s", want, out.String())
		}
	}
}
