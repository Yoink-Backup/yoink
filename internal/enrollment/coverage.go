package enrollment

import (
	"context"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// The states a Coverage adds to the registration's, for what its caller may not read.
const (
	// StateUnknown: whether the subject has a Registered DataSet, or is opted out, is not known.
	StateUnknown = "Unknown"
	// StateUnregistered: the subject has no DataSet; why is not known.
	StateUnregistered = "Unregistered"
)

// stateReasons say in a person's words why a subject in a state has no backup by the platform.
var stateReasons = map[string]string{
	"Ambiguous":               "More than one policy selects it, or more than one DataSet names it.",
	"APIUnavailable":          "The cluster does not serve the kind its DataSet names.",
	"Disabled":                "Opted out of the platform's backups, by an annotation or by its policy's default.",
	"ExplicitDataSetRequired": "Its policy requires a DataSet declared for it, and there is none.",
	"InputMismatch":           "Its DataSet's inputs are not the ones the procedure takes.",
	"InputsRequired":          "Its procedure needs inputs, which only a declared DataSet names.",
	"InvalidAnnotation":       "An enrollment or tier annotation on it or its namespace has a value the policy does not accept.",
	"InvalidProcedure":        "Its procedure declares what the platform cannot run.",
	"MissingProcedure":        "The procedure its policy names does not exist.",
	"NameConflict":            "Another subject or DataSet has the name its DataSet would take.",
	ObservedOnly:              "Opted out of the platform's backups; the points someone else makes of it are observed.",
	"ProcedureMismatch":       "Its DataSet names another procedure than its policy does.",
	StorageQuotaExceeded:      "A storage quota that refuses takes no new data set here.",
	"SubjectReplaced":         "It was created again under its name: its DataSet belongs to the former one.",
	"SubjectTypeMismatch":     "Its procedure does not accept subjects of its kind.",
	StateUnknown:              "Your sign-in may not read what decides its state.",
	"Unmatched":               "No policy selects the subject its DataSet names.",
	StateUnregistered:         "It has no DataSet; your sign-in may not read what says why.",
	"WouldRegister":           "It has no DataSet yet: the enrollment has not registered it.",
}

// CoverageReport is which of the subjects the enrollment policies select have no Registered DataSet, as far as the
// caller may read them. Its lists are complete only when Unread is empty.
type CoverageReport struct {
	Cluster string `json:"cluster"`
	// Policies counts the cluster's enrollment policies.
	Policies int `json:"policies"`
	// Subjects counts the subjects whose state is listed or counted here, Registered those with a Registered DataSet.
	Subjects   int `json:"subjects"`
	Registered int `json:"registered"`
	// Unprotected are the subjects without a Registered DataSet that are not opted out, OptedOut those that are
	// (Disabled, ObservedOnly), and Unknown those whose state the caller may not learn.
	Unprotected []Subject `json:"unprotected"`
	OptedOut    []Subject `json:"optedOut"`
	Unknown     []Subject `json:"unknown"`
	// Unread says, a sentence each, what the caller may not read and what the report lacks for it.
	Unread []string `json:"unread"`
	// Reasons says what each state of the listed subjects means.
	Reasons map[string]string `json:"reasons"`
}

// Subject is one subject of a CoverageReport. DataSet names the DataSet that names it, empty when it has none.
type Subject struct {
	Namespace  string `json:"namespace"`
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	DataSet    string `json:"dataSet,omitempty"`
	State      string `json:"state"`
	Policy     string `json:"policy,omitempty"`
}

// partial is what a Coverage read is limited to and could not see. Only Coverage sets it: the enrollment's passes fail
// on every refused request, as a failed list cannot produce a partial enrollment.
type partial struct {
	namespace  string
	policies   int
	unlisted   map[string]bool // subject kinds, as "<apiVersion> <Kind>"
	unread     []string
	procedures map[string]procedureRead
}

type procedureRead struct {
	obj *unstructured.Unstructured
	err error
}

// refused reports whether err is a refusal a Coverage read goes on after, and notes what the report lacks for it.
func (p *partial) refused(err error, note string) bool {
	if p == nil || !apierrors.IsForbidden(err) {
		return false
	}
	if !slices.Contains(p.unread, note) {
		p.unread = append(p.unread, note)
	}
	return true
}

// limit narrows a selector to the report's namespace; false when the selector selects nothing there.
func (p *partial) limit(s *Selector) bool {
	if p == nil || p.namespace == "" {
		return true
	}
	if s.Scope == "Cluster" {
		return s.DataSetNamespace == p.namespace
	}
	if s.Namespace != "" && s.Namespace != p.namespace {
		return false
	}
	s.Namespace = p.namespace
	return true
}

// unlistedKind notes a subject kind the caller may not list.
func (p *partial) unlistedKind(s Selector, gvr schema.GroupVersionResource, err error) bool {
	where := ""
	if s.Namespace != "" {
		where = " in namespace " + s.Namespace
	}
	if !p.refused(err, "You may not list "+gvr.GroupResource().String()+where+", so those stores are missing from these lists.") {
		return false
	}
	p.unlisted[s.APIVersion+" "+s.Kind] = true
	return true
}

// Coverage reads which subjects the enrollment policies select and have no Registered DataSet, in one namespace or, when
// it is empty, in all: the preview's decisions as far as the caller may read them. It writes nothing. It fails when the
// caller may not list the policies or the DataSets, without which nothing can be said.
func (c Controller) Coverage(ctx context.Context, namespace string) (CoverageReport, error) {
	read := &partial{namespace: namespace, unlisted: map[string]bool{}, procedures: map[string]procedureRead{}}
	c.partial = read
	report := CoverageReport{Cluster: c.Cluster, Unprotected: []Subject{}, OptedOut: []Subject{}, Unknown: []Subject{}, Reasons: map[string]string{}}
	preview, err := c.Preview(ctx, nil)
	if err != nil {
		return report, err
	}
	report.Policies, report.Unread = read.policies, append([]string{}, read.unread...)
	for _, r := range preview.Results {
		report.Subjects++
		if r.State == "Registered" {
			report.Registered++
			continue
		}
		list := &report.Unprotected
		switch r.State {
		case "Disabled", ObservedOnly:
			list = &report.OptedOut
		case StateUnknown:
			list = &report.Unknown
		}
		*list = append(*list, Subject{Namespace: r.Namespace, APIVersion: r.SubjectAPIVersion, Kind: r.SubjectKind, Name: r.SubjectName,
			DataSet: r.dataSet, State: r.State, Policy: r.Policy})
		report.Reasons[r.State] = stateReasons[r.State]
	}
	return report, nil
}
