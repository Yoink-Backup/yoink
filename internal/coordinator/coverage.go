package coordinator

import (
	"context"
	"time"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/metrics"
)

// Coverage serves the enrollment's coverage: per subject an enrollment policy selects, its registration state, as
// enrollment's read-only preview decides it. A subject the platform should protect but that no Registered DataSet
// covers stays visible whatever keeps it out: a policy or annotation that does not enroll it as intended, a name
// conflict, a missing procedure, or an enrollment runner that no longer runs (the subject stays WouldRegister).
type Coverage struct {
	// Preview is the enrollment's decisions for the live policies (enrollment's Controller.Preview), which write nothing.
	Preview func(context.Context) ([]enrollment.Result, error)
	Now     func() time.Time

	subjects, passed *metrics.Family
}

// Register registers the coverage's families.
func (c *Coverage) Register(reg *metrics.Registry) {
	c.subjects = reg.New("yoink_enrollment_subject", "gauge",
		"1 per subject an enrollment policy selects, labelled with its DataSet (<namespace>/<name>) and its registration state; only Registered subjects have a DataSet the coordinator runs.")
	c.passed = reg.New("yoink_enrollment_coverage_timestamp_seconds", "gauge",
		"When the coordinator last read the enrollment's coverage.")
}

// Pass reads the coverage once and replaces the served subjects. A failed read keeps the last pass's series and time.
func (c *Coverage) Pass(ctx context.Context) error {
	results, err := c.Preview(ctx)
	if err != nil {
		return err
	}
	values := map[string]float64{}
	labelSets := map[string]map[string]string{}
	for _, r := range results {
		labels := map[string]string{
			"dataset": r.Namespace + "/" + r.Name, "subject_kind": r.SubjectKind, "subject_name": r.SubjectName,
			"policy": r.Policy, "tier": r.Tier, "state": r.State,
		}
		id := r.Namespace + "/" + r.Name + "/" + r.SubjectAPIVersion + "/" + r.SubjectKind + "/" + r.SubjectName + "/" + r.State
		values[id]++
		labelSets[id] = labels
	}
	c.subjects.Replace(values, labelSets)
	c.passed.Set(nil, float64(c.Now().Unix()))
	return nil
}
