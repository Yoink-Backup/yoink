package statusview

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// ReadBackups lists the caller-visible Backups of the procedure-bound DataSets as runs.
func ReadBackups(ctx context.Context, client dynamic.Interface, cluster, namespace string) ([]Run, string, error) {
	return list(ctx, client.Resource(api.Backups).Namespace(namespace), "", func(o *unstructured.Unstructured) (Run, bool, error) {
		r, err := BackupRun(o, cluster)
		return r, true, err
	})
}

// explain is a class's plain wording from the failure catalog; nil for none or a class it does not know.
func explain(reason string) *failure.Explanation {
	if e, ok := failure.Explain(failure.Class(reason)); ok {
		return &e
	}
	return nil
}

// Tier is what a BackupTier promises a data set: how often it is captured, and its restore-test rules.
type Tier struct {
	CaptureEvery time.Duration
	RestoreTests []TierTest
	// PlanRef and RetentionRef name the tier's BackupPlan and RetentionStrategy.
	PlanRef, RetentionRef string
}

// TierTest is one restore-test rule of a tier: how often, which points it tests ("latest": the newest) and, where it
// names one, the site whose copy of them it reads.
type TierTest struct {
	Every  time.Duration
	Select []string
	Site   string
}

// ReadTier reads a BackupTier's cadence, restore-test rules and references, as TierOf does.
func ReadTier(ctx context.Context, client dynamic.Interface, tier string) (Tier, error) {
	o, err := client.Resource(api.BackupTiers).Get(ctx, tier, metav1.GetOptions{})
	if err != nil {
		return Tier{}, err
	}
	return TierOf(o)
}

// TierOf reads a BackupTier's cadence (spec.captureEvery), restore-test rules (spec.restoreTests), plan and retention
// references. A rule whose interval is no cadence is left out, as the coordinator's scheduler leaves it out.
func TierOf(o *unstructured.Unstructured) (Tier, error) {
	var spec struct {
		PlanRef      string `json:"planRef"`
		RetentionRef string `json:"retentionRef"`
		CaptureEvery string `json:"captureEvery"`
		RestoreTests []struct {
			Every   string   `json:"every"`
			Select  []string `json:"select"`
			SiteRef string   `json:"siteRef"`
		} `json:"restoreTests"`
	}
	if err := api.Decode(o.Object, &spec, "spec"); err != nil {
		return Tier{}, err
	}
	every, err := api.ParseCadence(spec.CaptureEvery)
	if err != nil {
		return Tier{}, err
	}
	t := Tier{CaptureEvery: every, PlanRef: spec.PlanRef, RetentionRef: spec.RetentionRef}
	for _, rule := range spec.RestoreTests {
		if every, err := api.ParseCadence(rule.Every); err == nil {
			t.RestoreTests = append(t.RestoreTests, TierTest{Every: every, Select: rule.Select, Site: rule.SiteRef})
		}
	}
	return t, nil
}
