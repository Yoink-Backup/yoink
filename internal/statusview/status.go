// Package statusview projects backup registrations and retained restore requests for operator interfaces.
package statusview

import (
	"context"
	"sort"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"
)

// Status contains the cluster's backup DataSets and retained Restore requests.
type Status struct {
	DataSetVersion string    `json:"-"` // List cursors for the caller's browser watches.
	RestoreVersion string    `json:"-"`
	Cluster        string    `json:"cluster"`
	Namespace      string    `json:"namespace,omitempty"`
	InventoryScope string    `json:"inventoryScope"`
	DataSets       []DataSet `json:"dataSets"`
	Restores       []Restore `json:"restores"`
	// DataSetEvents are the Events on the data sets, by namespace/name, newest first; EventsNote says why there are
	// none to show.
	DataSetEvents map[string][]Event `json:"-"`
	EventsNote    string             `json:"-"`
	// EventsDenied is a person who may not list Events in the namespace.
	EventsDenied bool `json:"-"`
	// The procedure-bound DataSets' runs and their tiers, for the web console. A caller who may not read Backups gets
	// none and BackupsUnreadable; a tier the caller may not read is missing.
	Backups           []Run           `json:"-"`
	BackupVersion     string          `json:"-"`
	BackupsUnreadable bool            `json:"-"`
	Tiers             map[string]Tier `json:"-"`
}

// DataSet projects a procedure-bound DataSet: its declaration and what the enrollment and the coordinator observed. An
// empty tier has not been reported.
type DataSet struct {
	Generation int64             `json:"-"`
	UID        string            `json:"-"`
	Created    metav1.Time       `json:"-"`
	Binding    *ProcedureBinding `json:"binding"`
	Namespace  string            `json:"namespace"`
	Name       string            `json:"name"`
	Tier       string            `json:"tier,omitempty"`
	// Schedule is a procedure-bound DataSet's next backup and restore test with their tier rules, and the slot that
	// waits for or was skipped because of an unfinished run, as the coordinator's scheduler recorded them.
	Schedule api.ScheduleStatus `json:"schedule,omitzero"`
	// Storage is what the repositories hold of the data set and the storage quotas that apply to it, as the
	// coordinator recorded them; nil while it recorded none.
	Storage *Storage `json:"storage,omitempty"`
	// Quota is the data set's own storage quota as it declares it (spec.quota): a quantity, "" for none.
	Quota string `json:"quota,omitempty"`
	// External marks a data set whose points the platform did not make (spec.points External).
	External bool `json:"external,omitempty"`
	// ExternalPoints is what the platform observes of an External data set's points; nil for a Sealed data set.
	ExternalPoints *ExternalPoints `json:"externalPoints,omitempty"`
	// Finished are the newest finished restores of the data set, oldest first, as its status keeps them after their
	// Restores are gone (status.restores).
	Finished []FinishedRestore `json:"finished,omitempty"`
	// Conditions are every condition the DataSet's status reports, verbatim, in its order.
	Conditions []NamedCondition `json:"-"`
}

// ExternalPoints is what the platform observes of the points someone else makes of a data set: who lists them (the
// ExternalPointPolicy, or the source an observed data set names), and the DataSet's status.external as the coordinator
// recorded it. They hold no lock of the platform's and are no backup of record.
type ExternalPoints struct {
	// Retired marks an explicit operator decision for this specific external resource.
	Retired bool `json:"-"`
	// Policy is the ExternalPointPolicy whose listing holds the points; Source says where an observed data set's
	// points are found instead, and ExpectedEvery how often one is expected there.
	Policy        string `json:"policy,omitempty"`
	Source        string `json:"source,omitempty"`
	ExpectedEvery string `json:"expectedEvery,omitempty"`
	// ResourceID and Location are what the points belong to at their maker's and where they lie.
	ResourceID string `json:"resourceID,omitempty"`
	Location   string `json:"location,omitempty"`
	// Points counts the listed points that can be restored; StoredBytes is what their maker reports for them.
	Points           int64        `json:"points,omitempty"`
	StoredBytes      int64        `json:"storedBytes,omitempty"`
	Newest           *metav1.Time `json:"newest,omitempty"`
	Oldest           *metav1.Time `json:"oldest,omitempty"`
	RemovedEarly     int64        `json:"removedEarly,omitempty"`
	LastRemovedEarly *metav1.Time `json:"lastRemovedEarly,omitempty"`
	// Every, Retention and ScheduleDisabled are the maker's schedule as it reports it.
	Every            string `json:"every,omitempty"`
	Retention        string `json:"retention,omitempty"`
	ScheduleDisabled bool   `json:"scheduleDisabled,omitempty"`
	// LastListed is the newest successful listing, ListError why the newest listing failed.
	LastListed *metav1.Time `json:"lastListed,omitempty"`
	ListError  string       `json:"listError,omitempty"`
	// OpenCopies are the copies restores made that are not dealt with: reachable publicly, not released, or left by
	// a Restore deleted before it ended. They stay after their Restores are gone.
	OpenCopies []ExternalCopy `json:"openCopies,omitempty"`
}

// ExternalCopy is a copy a restore of an external point made that is not dealt with, as the DataSet's status keeps it.
type ExternalCopy struct {
	CopyName    string       `json:"copyName"`
	Restore     string       `json:"restore"`
	ID          string       `json:"id,omitempty"`
	Finished    *metav1.Time `json:"finished,omitempty"`
	PublicSince *metav1.Time `json:"publicSince,omitempty"`
	Unreleased  string       `json:"unreleased,omitempty"`
}

// FinishedRestore is one finished restore of a data set, as the DataSet's status.restores keeps it from the journal's
// record: a restore test or a restore a person asked for, of a sealed or an external point.
type FinishedRestore struct {
	Restore     string       `json:"restore"`
	Mode        string       `json:"mode,omitempty"`
	RequestedBy string       `json:"requestedBy,omitempty"`
	Reason      string       `json:"reason,omitempty"`
	Tier        string       `json:"tier,omitempty"`
	Finished    *metav1.Time `json:"finished,omitempty"`
	Phase       string       `json:"phase"`
	Point       string       `json:"point,omitempty"`
	// Check is "replacement" for a replacement check and "olderPoint" for a person's restore test of an older point,
	// neither a restore test of the newest point; Class is its outcome's class, such as
	// Verified or RestoredNothing, unset for a restore shown before the platform wrote it here.
	Check string `json:"check,omitempty"`
	Class string `json:"class,omitempty"`
	// Selects are what a scheduled restore test selected, where that is more than the newest point.
	Selects []string `json:"selects,omitempty"`
	// Site is the site whose copy a scheduled restore test read, where its rule names one.
	Site string `json:"site,omitempty"`
	// Seconds is how long it took from its request; DataAgeSeconds how old the restored data was at the request.
	Seconds        *int64 `json:"seconds,omitempty"`
	DataAgeSeconds *int64 `json:"dataAgeSeconds,omitempty"`
	// Copy is a separate copy's new store or an external point's copy at its maker's; the rest is an external point's.
	Copy           string       `json:"copy,omitempty"`
	ExposedSeconds *int64       `json:"exposedSeconds,omitempty"`
	Released       *metav1.Time `json:"released,omitempty"`
	Unreleased     string       `json:"unreleased,omitempty"`
}

// Storage is a DataSet's status.storage: the bytes the platform's repositories hold of it (all copies at all sites, as
// stored), what its newest point captured, the stored bytes expected once as much expires as is written, the bytes per
// place, the quotas that apply (per level the most restrictive, the binding one marked) and why its captures are
// refused, if they are.
type Storage struct {
	Measured       *metav1.Time      `json:"measured,omitempty"`
	StoredBytes    int64             `json:"storedBytes"`
	LogicalBytes   int64             `json:"logicalBytes,omitempty"`
	ProjectedBytes int64             `json:"projectedBytes"`
	Locations      []StorageLocation `json:"locations,omitempty"`
	Quotas         []StorageQuota    `json:"quotas,omitempty"`
	CaptureRefused string            `json:"captureRefused,omitempty"`
}

// StorageLocation is what one place holds of a data set: a site and one of its repositories (class Sealed), or where
// points the platform did not make lie (class External), which count toward no quota.
type StorageLocation struct {
	Name           string       `json:"name"`
	Repository     string       `json:"repository,omitempty"`
	Class          string       `json:"class,omitempty"`
	StoredBytes    int64        `json:"storedBytes"`
	LogicalBytes   int64        `json:"logicalBytes,omitempty"`
	ProjectedBytes int64        `json:"projectedBytes,omitempty"`
	Measured       *metav1.Time `json:"measured,omitempty"`
}

// StorageQuota is one quota that applies to a data set, with its scope's use: the cluster's, the namespace's or the
// data set's own (Level), the BackupQuota's name, and whether it binds.
type StorageQuota struct {
	Level          string `json:"level"`
	Name           string `json:"name,omitempty"`
	LimitBytes     int64  `json:"limitBytes"`
	UsedBytes      int64  `json:"usedBytes"`
	ProjectedBytes int64  `json:"projectedBytes"`
	Enforcement    string `json:"enforcement"`
	State          string `json:"state"`
	Binding        bool   `json:"binding,omitempty"`
}

// NamedCondition is one condition of an object's status as it reports it.
type NamedCondition struct {
	Type string
	Condition
	Changed *metav1.Time
}

// ResourceRef describes the Kubernetes object named by a DataSet declaration.
type ResourceRef struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// ProcedureBinding exposes the declaration and the observed enrollment decision visible to the caller.
type ProcedureBinding struct {
	Subject   ResourceRef            `json:"subject"`
	Procedure ResourceRef            `json:"procedure"`
	Inputs    map[string]ResourceRef `json:"inputs,omitempty"`
	State     string                 `json:"state"`
	Policy    string                 `json:"policy,omitempty"`
}

// Condition is a Kubernetes condition's state, reason and message. Its writers keep messages to names and counts,
// never data, keys or a tool's output, and the caller may read them on the object with their own identity.
type Condition struct {
	Status  metav1.ConditionStatus `json:"status"`
	Reason  string                 `json:"reason,omitempty"`
	Message string                 `json:"message,omitempty"`
}

// Restore is a retained request, including its progress.
type Restore struct {
	UID              string      `json:"-"`
	SourceUID        string      `json:"-"`
	ExportUID        string      `json:"-"`
	RequestedPoint   string      `json:"requestedPoint,omitempty"`
	ReplacementCheck bool        `json:"-"`
	OlderPoint       bool        `json:"-"`
	Namespace        string      `json:"namespace"`
	Name             string      `json:"name"`
	DataSet          string      `json:"dataSet"`
	Mode             string      `json:"mode"`
	Created          metav1.Time `json:"created"`
	Phase            string      `json:"phase,omitempty"`
	Steps            []Step      `json:"steps,omitempty"`
	// Explanation is a failed Restore's class (Outcome's reason) in plain words, nil for a class the catalog does not
	// know.
	Explanation *failure.Explanation `json:"explanation,omitempty"`
	// Schedule is the tier rule of a restore test the coordinator started, nil for a person's Restore; Outcome is its
	// condition Succeeded. RequestedBy is who requested the Restore, as admission recorded it, and Reason why, in their
	// words.
	Schedule *api.RunSchedule `json:"-"`
	// ChangeTest is the content digest and step image of a change test the coordinator started, nil otherwise.
	ChangeTest  *api.ChangeTest `json:"-"`
	RequestedBy string          `json:"-"`
	Reason      string          `json:"-"`
	// Stop is a person's stop of a procedure Restore, as admission recorded it.
	Stop    *api.RunStop `json:"-"`
	Outcome Condition    `json:"-"`
	// FailedAt is when Succeeded became false. A step can finish before the restore reports its outcome.
	FailedAt *metav1.Time `json:"-"`
}

// Step reports when a restore step ran, how it ended with its message, and the attempts, the Pods that ran it.
type Step struct {
	Name     string       `json:"name"`
	State    string       `json:"state"`
	Started  *metav1.Time `json:"started,omitempty"`
	Finished *metav1.Time `json:"finished,omitempty"`
	Message  string       `json:"message,omitempty"`
	// Reason is a failed step's class in the failure catalog and Explanation its plain wording.
	Reason      string               `json:"reason,omitempty"`
	Explanation *failure.Explanation `json:"explanation,omitempty"`
	Attempts    []api.Attempt        `json:"attempts,omitempty"`
}

// conditionsOf reads every condition of an object's status, verbatim and in its order.
func conditionsOf(o *unstructured.Unstructured) []NamedCondition {
	var status struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if api.Decode(o.Object, &status, "status") != nil {
		return nil
	}
	found := make([]NamedCondition, 0, len(status.Conditions))
	for _, c := range status.Conditions {
		n := NamedCondition{Type: c.Type, Condition: Condition{Status: c.Status, Reason: c.Reason, Message: c.Message}}
		if !c.LastTransitionTime.IsZero() {
			changed := c.LastTransitionTime
			n.Changed = &changed
		}
		found = append(found, n)
	}
	return found
}

// ValidNamespace reports whether a supplied Kubernetes namespace is a DNS label.
func ValidNamespace(name string) bool { return len(validation.IsDNS1123Label(name)) == 0 }

// ReadStatus reads with the supplied caller's client. A denied or failed list returns no partial view.
func ReadStatus(ctx context.Context, client dynamic.Interface, cluster, namespace string) (Status, error) {
	sets, setVersion, err := list(ctx, client.Resource(api.DataSets).Namespace(namespace), "", DataSetView)
	if err != nil {
		return Status{}, err
	}
	restores, restoreVersion, err := ReadRestores(ctx, client, cluster, namespace)
	if err != nil {
		return Status{}, err
	}
	sort.Slice(sets, func(i, j int) bool {
		a, b := sets[i], sets[j]
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return Status{DataSetVersion: setVersion, RestoreVersion: restoreVersion, Cluster: cluster, Namespace: namespace, InventoryScope: "registeredDataSets", DataSets: sets, Restores: restores}, nil
}

// ReadRestores lists the caller-visible restore requests in creation order, newest first.
func ReadRestores(ctx context.Context, client dynamic.Interface, cluster, namespace string) ([]Restore, string, error) {
	restores, restoreVersion, err := list(ctx, client.Resource(api.Restores).Namespace(namespace), "", func(o *unstructured.Unstructured) (Restore, bool, error) {
		return restoreView(o, cluster)
	})
	if err != nil {
		return nil, "", err
	}
	sort.Slice(restores, func(i, j int) bool {
		a, b := restores[i], restores[j]
		if !a.Created.Equal(&b.Created) {
			return a.Created.After(b.Created.Time)
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return restores, restoreVersion, nil
}

// DataSetView projects one caller-visible DataSet; false for one that names no procedure, which nothing backs up.
func DataSetView(o *unstructured.Unstructured) (DataSet, bool, error) {
	var spec struct {
		Subject   ResourceRef            `json:"subjectRef"`
		Procedure *ResourceRef           `json:"procedureRef"`
		Inputs    map[string]ResourceRef `json:"inputs"`
		Points    string                 `json:"points"`
		Quota     *struct {
			StoredBytes resource.Quantity `json:"storedBytes"`
		} `json:"quota"`
		Source *struct {
			ObjectPrefix *struct {
				SiteRef       string `json:"siteRef"`
				Prefix        string `json:"prefix"`
				ExpectedEvery string `json:"expectedEvery"`
				Backend       struct {
					Bucket string `json:"bucket"`
				} `json:"backend"`
			} `json:"objectPrefix"`
		} `json:"source"`
	}
	if err := api.Decode(o.Object, &spec, "spec"); err != nil {
		return DataSet{}, false, err
	}
	observedOnly := spec.Points == "External" && spec.Source != nil
	if spec.Procedure == nil && !observedOnly {
		return DataSet{}, false, nil
	}
	if spec.Procedure == nil {
		spec.Procedure = &ResourceRef{} // an observed data set binds no procedure
	}
	var observed struct {
		api.ScheduleStatus
		Enrollment *struct {
			Generation int64  `json:"observedGeneration"`
			State      string `json:"state"`
			Policy     string `json:"policy"`
			Tier       string `json:"tier"`
		} `json:"enrollment"`
		Storage  *Storage          `json:"storage"`
		Restores []FinishedRestore `json:"restores"`
		External *struct {
			LastListed       *metav1.Time   `json:"lastListed"`
			ListError        string         `json:"listError"`
			OpenCopies       []ExternalCopy `json:"openCopies"`
			Newest           *metav1.Time   `json:"newest"`
			Oldest           *metav1.Time   `json:"oldest"`
			Points           int64          `json:"points"`
			RemovedEarly     int64          `json:"removedEarly"`
			LastRemovedEarly *metav1.Time   `json:"lastRemovedEarly,omitempty"`
			StoredBytes      int64          `json:"storedBytes"`
			Resource         struct {
				ID       string `json:"id"`
				Location string `json:"location"`
			} `json:"resource"`
			Schedule struct {
				Disabled  bool   `json:"disabled"`
				Every     string `json:"every"`
				Retention string `json:"retention"`
			} `json:"schedule"`
		} `json:"external"`
	}
	if err := api.Decode(o.Object, &observed, "status"); err != nil {
		return DataSet{}, false, err
	}
	b := &ProcedureBinding{Subject: spec.Subject, Procedure: *spec.Procedure, Inputs: spec.Inputs, State: "Pending"}
	d := DataSet{UID: string(o.GetUID()), Generation: o.GetGeneration(), Created: o.GetCreationTimestamp(), Namespace: o.GetNamespace(), Name: o.GetName(), Binding: b,
		Schedule: observed.ScheduleStatus, Storage: observed.Storage, External: spec.Points == "External", Finished: observed.Restores}
	if spec.Quota != nil {
		d.Quota = spec.Quota.StoredBytes.String()
	}
	if d.External {
		x := &ExternalPoints{Policy: o.GetLabels()[api.Key("external-point-policy")]}
		if spec.Source != nil && spec.Source.ObjectPrefix != nil {
			p := spec.Source.ObjectPrefix
			x.Source, x.ExpectedEvery = "the objects under "+p.Prefix+" in bucket "+p.Backend.Bucket+" at site "+p.SiteRef, p.ExpectedEvery
		}
		if e := observed.External; e != nil {
			x.ResourceID, x.Location, x.Points, x.StoredBytes, x.Newest, x.Oldest = e.Resource.ID, e.Resource.Location, e.Points, e.StoredBytes, e.Newest, e.Oldest
			x.LastRemovedEarly = e.LastRemovedEarly
			x.RemovedEarly, x.Every, x.Retention, x.ScheduleDisabled = e.RemovedEarly, e.Schedule.Every, e.Schedule.Retention, e.Schedule.Disabled
			x.LastListed, x.ListError, x.OpenCopies = e.LastListed, e.ListError, e.OpenCopies
		}
		annotations := o.GetAnnotations()
		x.Retired = x.Policy != "" && x.ResourceID != "" && annotations[api.Key("external-resource")] == x.ResourceID &&
			annotations[api.Key("retired-resource")] == x.ResourceID
		d.ExternalPoints = x
	}
	if e := observed.Enrollment; e != nil && e.Generation == o.GetGeneration() && e.State != "" {
		b.State, b.Policy, d.Tier = e.State, e.Policy, e.Tier
	}
	d.Conditions = conditionsOf(o)
	return d, true, nil
}

// RestoreOf projects one caller-visible Restore; false for one that names no DataSet and no point, which nothing runs.
func RestoreOf(o *unstructured.Unstructured, cluster string) (Restore, bool, error) {
	return restoreView(o, cluster)
}

func restoreView(o *unstructured.Unstructured, cluster string) (Restore, bool, error) {
	var spec api.RestoreSpec
	var st api.RestoreStatus
	if err := api.Decode(o.Object, &spec, "spec"); err != nil {
		return Restore{}, false, err
	}
	if !spec.ProcedureBound() {
		return Restore{}, false, nil
	}
	if err := api.Decode(o.Object, &st, "status"); err != nil {
		return Restore{}, false, err
	}
	// who asked for it and why, as admission recorded it in its authorization, and the tier rule of a scheduled restore
	// test
	var who struct {
		Reason           string           `json:"reason"`
		Schedule         *api.RunSchedule `json:"schedule"`
		ChangeTest       *api.ChangeTest  `json:"changeTest"`
		ReplacementCheck *struct{}        `json:"replacementCheck"`
		Stop             *api.RunStop     `json:"stop"`
		Authorization    struct {
			RequestedBy string `json:"requestedBy"`
		} `json:"authorization"`
	}
	if err := api.Decode(o.Object, &who, "spec"); err != nil {
		return Restore{}, false, err
	}
	r := Restore{
		UID: string(o.GetUID()), Namespace: o.GetNamespace(), Name: o.GetName(), Mode: spec.Mode, Created: o.GetCreationTimestamp(),
		Phase: st.Phase, RequestedBy: who.Authorization.RequestedBy, Reason: who.Reason, Stop: who.Stop,
	}
	if record, err := api.ExportRestore(o); err == nil && record.Spec.Authorization.Cluster == cluster {
		r.SourceUID = record.Spec.Authorization.DataSetUID
		r.ExportUID = record.Metadata.UID
	}
	if spec.DataSetRef != nil {
		r.DataSet = spec.DataSetRef.Name
	}
	if spec.RecoveryPointRef != nil {
		r.RequestedPoint = spec.RecoveryPointRef.ID
	} else if spec.Mode == api.ModeInto {
		// an into restores the final point it took
		r.RequestedPoint = st.FinalPoint
	}
	// the tier rule the scheduler records, which only it may write
	r.Schedule, r.ChangeTest = who.Schedule, who.ChangeTest
	r.ReplacementCheck = who.ReplacementCheck != nil
	r.OlderPoint, _, _ = unstructured.NestedBool(o.Object, "status", "olderPoint")
	r.Outcome.Status = metav1.ConditionUnknown
	if c := meta.FindStatusCondition(st.Conditions, "Succeeded"); c != nil {
		r.Outcome = Condition{Status: c.Status, Reason: c.Reason, Message: c.Message}
		if c.Status == metav1.ConditionFalse && !c.LastTransitionTime.IsZero() {
			r.FailedAt = &c.LastTransitionTime
		}
	}
	if r.Outcome.Status == metav1.ConditionFalse {
		r.Explanation = explain(r.Outcome.Reason)
	}
	for _, step := range st.Steps {
		r.Steps = append(r.Steps, Step{Name: step.Name, State: step.State, Started: step.Started, Finished: step.Finished, Message: step.Message,
			Reason: step.Reason, Explanation: explain(step.Reason), Attempts: step.Attempts})
	}
	return r, true, nil
}
