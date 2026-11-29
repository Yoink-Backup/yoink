package enrollment

import (
	"context"
	"errors"
	"sort"

	"github.com/Yoink-Backup/yoink/internal/api"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PreviewReport is a read-only projection of registration decisions, including unavailable subject APIs.
type PreviewReport struct {
	Cluster          string   `json:"cluster"`
	ProposedPolicy   string   `json:"proposedPolicy,omitempty"`
	BindingAPIServed bool     `json:"bindingAPIServed"`
	Unserved         []string `json:"unservedSubjectAPIs"`
	Results          []Result `json:"results"`
}

// Preview evaluates live policies, optionally overlaying one proposal by name, without registering or updating DataSets.
func (c Controller) Preview(ctx context.Context, proposal *unstructured.Unstructured) (PreviewReport, error) {
	report := PreviewReport{Cluster: c.Cluster}
	if proposal != nil {
		if proposal.GetAPIVersion() != policies.GroupVersion().String() || proposal.GetKind() != "BackupEnrollmentPolicy" || len(validation.IsDNS1123Subdomain(proposal.GetName())) != 0 || proposal.GetNamespace() != "" || proposal.GetDeletionTimestamp() != nil {
			return report, errors.New("expected a named cluster-scoped v1alpha2 BackupEnrollmentPolicy")
		}
		report.ProposedPolicy = proposal.GetName()
	}
	inv, err := c.inspect(ctx, nil, proposal)
	if err != nil {
		return report, err
	}
	_, served, err := c.resource(Selector{APIVersion: sets.GroupVersion().String(), Kind: "DataSet"})
	if err != nil {
		return report, err
	}
	readSets := sets
	if !served {
		readSets = api.DataSets
	}
	report.BindingAPIServed = served
	results, err := c.registrations(ctx, inv, readSets, true)
	if err != nil {
		return report, err
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].Namespace != results[j].Namespace {
			return results[i].Namespace < results[j].Namespace
		}
		a, b := results[i], results[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.SubjectAPIVersion != b.SubjectAPIVersion {
			return a.SubjectAPIVersion < b.SubjectAPIVersion
		}
		return a.SubjectKind < b.SubjectKind
	})
	report.Results = append([]Result{}, results...)
	report.Unserved = append([]string{}, inv.Unserved...)
	return report, nil
}
