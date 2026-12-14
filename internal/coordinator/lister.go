package coordinator

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"
	"github.com/Yoink-Backup/yoink/internal/failure"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// Policies are the admin's ExternalPointPolicies.
var Policies = api.DataSets.GroupVersion().WithResource("externalpointpolicies")

// The names the listing of external points goes by.
var (
	// LabelExternalPolicy names, on an External DataSet, the ExternalPointPolicy whose listing holds its points, and
	// on a list Job and a listing's ConfigMap the policy they belong to.
	LabelExternalPolicy = api.Key("external-point-policy")
	// AnnotationExternalResource names, on an External DataSet, the resource its points belong to at their maker's,
	// as its store says it: the value a listed point's resource is compared with.
	AnnotationExternalResource = api.Key("external-resource")
	// annotationListRecorded marks a finished list Job whose outcome the coordinator recorded.
	annotationListRecorded = api.Key("list-recorded")
	// annotationListingDigest is, on a listing's ConfigMap, the digest of the points it holds.
	annotationListingDigest = api.Key("listing-digest")
)

const (
	// ListServiceAccount runs the list Jobs' Pods; it holds no right and mounts no token.
	ListServiceAccount = "yoink-list"
	// ListPlanEnv is the variable a list Job's container reads its plan from: a step's command, or the report's mapping.
	ListPlanEnv = "YOINK_LIST_PLAN"
	// listReportContainer is the list Job's last container, whose log is the listing's report.
	listReportContainer = "report"
	// listingKey is a listing ConfigMap's key: the points as JSON, gzip-compressed.
	listingKey = "points.json.gz"
	// removalTotalsKey holds the absolute counts to record with a changed listing, including on retry.
	removalTotalsKey = "removed-early.json.gz"
	// missingKey holds the points the newest listing lacks before their expiry, which the next listing confirms or
	// clears: missingPoint as JSON, gzip-compressed.
	missingKey = "missing.json.gz"
	// maxListReport bounds the report the coordinator reads from a list Job's log.
	maxListReport = 64 << 20
	// finishedJobTTL is how long a finished Job that no run owns (a list or bundle Job) stays: for a person to read its
	// steps' logs, and well past the coordinator's next pass, which records its end.
	finishedJobTTL = int32(3600)
)

// Lister lists the points someone else makes: for every ExternalPointPolicy it runs the list action of the policy's
// procedure once per poll, as a Job in the platform's namespace for external points, and records the listing in the
// policy's External DataSets (status.external) and in one ConfigMap per policy in the journal.
//
// The Job's steps run in the images the procedure's runtimes declare, by digest, with the policy's credential as
// their environment; the platform's program only starts each tool and keeps its output. The last container holds no
// credential: it maps the tools' output to points as the procedure declares and prints the listing, which the
// coordinator reads from its log. The platform writes nothing to the points' maker.
type Lister struct {
	// WorkloadPriorityClassName selects the host PriorityClass for newly created workloads.
	WorkloadPriorityClassName string
	Kube                      kubernetes.Interface
	Platform                  dynamic.Interface
	// Namespace is the platform's namespace for external points, where the list Jobs run and the policies' credentials
	// lie; Journal holds the listings.
	Namespace, Journal string
	PlatformImage      string
	// Deadline is each list step's; Resources bound a step that declares none.
	Deadline  time.Duration
	Resources core.ResourceRequirements
	Now       func() time.Time
	// Logs reads a container's log; nil reads it from the API server.
	Logs func(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error)

	// Log says, once per listing, how many points it holds that name no resource; nil says nothing.
	Log *slog.Logger

	up, listed, removed, disabled, info, credential, unreleased, public, publicSeconds, exposedSeconds, exposedSince, unattributed *metrics.Family

	// reading serializes the starts of access Jobs: the pass and ReadHolds, which run beside each other, never start
	// two readings of one copy
	reading sync.Mutex
}

// listPolicy is what the lister reads of an ExternalPointPolicy.
type listPolicy struct {
	PollEvery    string            `json:"pollEvery"`
	Source       map[string]string `json:"source"`
	ProcedureRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"procedureRef"`
	Credentials *struct {
		SecretRef struct {
			Name string `json:"name"`
		} `json:"secretRef"`
		RestoreSecretRef *struct {
			Name string `json:"name"`
		} `json:"restoreSecretRef"`
		RestoreMaxAge string `json:"restoreMaxAge"`
	} `json:"credentials"`
	CopyAccess *struct {
		AllowedAddresses    []string `json:"allowedAddresses"`
		ReleaseExposedAfter string   `json:"releaseExposedAfter"`
	} `json:"copyAccess"`
}

// externalRef names a runtime.
type externalRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// externalStep is a step of a list, restore, verify or release action as the coordinator reads it.
type externalStep struct {
	Bind       string                  `json:"bind"`
	Failures   []failure.Declared      `json:"failures"`
	Files      map[string]string       `json:"files"`
	ForEach    *externalpoints.ForEach `json:"forEach"`
	Exec       []string                `json:"exec"`
	Env        map[string]string       `json:"env"`
	Resources  *api.Resources          `json:"resources"`
	RuntimeRef *externalRef            `json:"runtimeRef"`
	Stdout     struct {
		File string `json:"file"`
	} `json:"stdout"`
	WritablePaths []string `json:"writablePaths"`
	// Restricts is a restore step's that restricts the copy's access list: the restore holds after it (restrictHold).
	Restricts bool `json:"restricts"`
}

// listProcedure is what the lister reads of a procedure of External points.
type listProcedure struct {
	Points     string      `json:"points"`
	RuntimeRef externalRef `json:"runtimeRef"`
	Actions    struct {
		List    []externalStep `json:"list"`
		Restore []externalStep `json:"restore"`
		Verify  []externalStep `json:"verify"`
		Release []externalStep `json:"release"`
		Close   []externalStep `json:"close"`
		Inspect []externalStep `json:"inspect"`
		Access  []externalStep `json:"access"`
	} `json:"actions"`
	ExternalPoints *struct {
		externalpoints.Mapping
		AllowPublicVerify bool                        `json:"allowPublicVerify"`
		Copy              *externalpoints.CopyMapping `json:"copy"`
		RunSecrets        []string                    `json:"runSecrets"`
		VerifyBinding     *struct {
			GrantRef  string `json:"grantRef"`
			ConfigRef string `json:"configRef"`
		} `json:"verifyBinding"`
	} `json:"externalPoints"`
}

// Pass moves every policy's listing once: it records the list Jobs that ended and starts the one that is due. One
// policy's failure never holds up another's.
func (l *Lister) Pass(ctx context.Context) error {
	policies, err := l.Platform.Resource(Policies).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list ExternalPointPolicies: %w", err)
	}
	var errs []error
	for i := range policies.Items {
		if err := l.pass(ctx, &policies.Items[i]); err != nil {
			errs = append(errs, fmt.Errorf("ExternalPointPolicy %s: %w", policies.Items[i].GetName(), err))
		}
	}
	errs = append(errs, l.serve(ctx))
	return errors.Join(errs...)
}

// serve replaces the listed data sets' series with what their DataSets record: the policy that lists each, and whether
// its points' maker has its schedule switched off (known once a listing reported a schedule).
func (l *Lister) serve(ctx context.Context) error {
	if l.info == nil {
		return nil
	}
	sets, err := l.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{LabelSelector: LabelExternalPolicy})
	if err != nil {
		return fmt.Errorf("list DataSets: %w", err)
	}
	info, disabled, removed := map[string]float64{}, map[string]float64{}, map[string]float64{}
	removedLabels := map[string]map[string]string{}
	infoLabels, disabledLabels := map[string]map[string]string{}, map[string]map[string]string{}
	for i := range sets.Items {
		ds := &sets.Items[i]
		if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points != api.PointsExternal {
			continue
		}
		name := ds.GetNamespace() + "/" + ds.GetName()
		st := externalOf(ds)
		location := "external"
		if st.Resource != nil && st.Resource.Location != "" {
			location = st.Resource.Location
		}
		info[name], infoLabels[name] = 1, map[string]string{"dataset": name, "location": location, "source": ds.GetLabels()[LabelExternalPolicy]}
		if st.Schedule != nil {
			disabledLabels[name] = map[string]string{"dataset": name, "location": location}
			disabled[name] = 0
			if st.Schedule.Disabled {
				disabled[name] = 1
			}
		}
		removed[name], removedLabels[name] = float64(st.RemovedEarly), map[string]string{"dataset": name}
	}
	l.removed.Replace(removed, removedLabels)
	l.info.Replace(info, infoLabels)
	l.disabled.Replace(disabled, disabledLabels)
	return l.copies(ctx, sets.Items)
}

// The DataSet conditions about the copies restores of its external points made.
const (
	// ConditionCopyUnreleased is True while a copy may still exist at the points' maker that should be gone: it costs
	// money and holds data.
	ConditionCopyUnreleased = "ExternalCopyUnreleased"
	// ConditionCopyPublic is True while a copy is not shown reachable only privately: a copy of the store's data that
	// anyone may reach.
	ConditionCopyPublic = "ExternalCopyPublic"
)

// copies says, per External DataSet, which copies its restores made are not dealt with: as the DataSet's conditions
// and as series. It reads them from the DataSet's status.external.openCopies, which comes from the data set's ledger
// in the journal and so outlives the Restores; a copy whose Restore is gone before it ended counts as not released. A copy a person
// names in the DataSet's annotation AnnotationCopiesGone is recorded as confirmed gone and leaves the warnings,
// unless its Restore still runs.
func (l *Lister) copies(ctx context.Context, sets []unstructured.Unstructured) error {
	restores, err := l.Platform.Resource(Restores).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Restores: %w", err)
	}
	running := map[string]bool{}
	for i := range restores.Items {
		phase, _, _ := unstructured.NestedString(restores.Items[i].Object, "status", "phase")
		running[string(restores.Items[i].GetUID())] = !api.RestoreFinished(phase)
	}
	unreleased, public, seconds, exposed, labels := map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]map[string]string{}
	exposedSince := map[string]float64{}
	var errs []error
	for i := range sets {
		ds := &sets[i]
		if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points != api.PointsExternal {
			continue
		}
		name := ds.GetNamespace() + "/" + ds.GetName()
		var st struct {
			OpenCopies []ExternalCopy `json:"openCopies"`
		}
		if raw, found, _ := unstructured.NestedMap(ds.Object, "status", "external"); found {
			_ = api.Decode(map[string]any{"external": raw}, &st, "external")
		}
		gone := strings.FieldsFunc(ds.GetAnnotations()[AnnotationCopiesGone], func(r rune) bool { return r == ',' || r == ' ' })
		var left, open, confirmed []string
		var oldest, oldestExposed time.Time
		for _, c := range st.OpenCopies {
			runs, exists := running[c.UID]
			if slices.Contains(gone, c.CopyName) && !runs {
				confirmed = append(confirmed, c.UID)
				continue
			}
			if c.Unreleased != "" || (c.Finished == "" && !exists) {
				left = append(left, c.Restore)
			}
			for _, at := range []string{c.ExposedSince, c.ObservedExposedSince} {
				if since, err := time.Parse(time.RFC3339, at); err == nil && c.PublicSince != "" && (oldestExposed.IsZero() || since.Before(oldestExposed)) {
					oldestExposed = since
				}
			}
			if since, err := time.Parse(time.RFC3339, c.PublicSince); err == nil {
				open = append(open, c.Restore)
				if oldest.IsZero() || since.Before(oldest) {
					oldest = since
				}
			}
		}
		if len(confirmed) > 0 {
			if err := confirmCopiesGone(ctx, l.Kube, l.Platform, l.Journal, ds.GetNamespace(), ds.GetName(), confirmed, l.Now()); err != nil {
				errs = append(errs, err)
			} else if fresh, err := l.Platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Get(ctx, ds.GetName(), metav1.GetOptions{}); err == nil {
				// the confirmation changed the DataSet's status: its conditions are set on what it left
				ds.Object = fresh.Object
			}
		}
		labels[name] = map[string]string{"dataset": name}
		unreleased[name], public[name], seconds[name], exposed[name] = float64(len(left)), float64(len(open)), 0, 0
		if !oldest.IsZero() {
			seconds[name] = max(l.Now().Sub(oldest).Seconds(), 0)
		}
		if !oldestExposed.IsZero() {
			exposed[name] = max(l.Now().Sub(oldestExposed).Seconds(), 0)
			exposedSince[name] = float64(oldestExposed.Unix())
		}
		slices.Sort(left)
		slices.Sort(open)
		errs = append(errs, l.copyCondition(ctx, ds, ConditionCopyUnreleased, left, "Released", "No restore of this data set's points left a copy at the points' maker.", "CopyLeft",
			fmt.Sprintf("%d restore(s) left a copy at the points' maker that is not released, which costs money and holds data: %s. "+
				"status.external.openCopies says why for each. A copy the platform cannot release stays here until a person removes it at its maker and names it in the DataSet's annotation %s.",
				len(left), strings.Join(left, ", "), AnnotationCopiesGone)))
		errs = append(errs, l.copyCondition(ctx, ds, ConditionCopyPublic, open, "Private", "No copy a restore of this data set's points made is reachable publicly.", "NotShownPrivate",
			fmt.Sprintf("%d copy(ies) restores of this data set's points made are not shown reachable only privately, the oldest since %s: %s. "+
				"A copy counts as public from the start of its restore steps until a step shows it private; one still public when its restore ends is closed or released.",
				len(open), stamp(oldest), strings.Join(open, ", "))))
	}
	l.unreleased.Replace(unreleased, labels)
	l.public.Replace(public, labels)
	l.publicSeconds.Replace(seconds, labels)
	l.exposedSeconds.Replace(exposed, labels)
	l.exposedSince.Replace(exposedSince, labels)
	return errors.Join(errs...)
}

// copyCondition sets one of the DataSet's conditions about copies: True with the message while restores are named,
// else False. A data set that never had the condition carries none.
func (l *Lister) copyCondition(ctx context.Context, ds *unstructured.Unstructured, kind string, restores []string, clear, clearMessage, reason, message string) error {
	want := map[string]any{"type": kind, "status": "False", "reason": clear, "message": clearMessage, "observedGeneration": ds.GetGeneration()}
	if len(restores) > 0 {
		want["status"], want["reason"], want["message"] = "True", reason, clip(message)
	} else if existing, _, _ := unstructured.NestedSlice(ds.Object, "status", "conditions"); !slices.ContainsFunc(existing, func(c any) bool {
		m, ok := c.(map[string]any)
		return ok && m["type"] == kind
	}) {
		return nil
	}
	return setDataSetCondition(ctx, l.Platform, ds, want, l.Now())
}

// ConditionCredentialFresh is the ExternalPointPolicy condition that is False while the restore credential is missing
// or has not changed for longer than restoreMaxAge: a credential that looks long-lived.
const ConditionCredentialFresh = "RestoreCredentialFresh"

// freshness records how old a policy's restore credential is: as the policy's condition and as a series.
func (l *Lister) freshness(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy) error {
	labels := map[string]string{"source": policy.GetName()}
	if c := spec.Credentials; c == nil || c.RestoreSecretRef == nil || c.RestoreSecretRef.Name == "" {
		return nil
	}
	limit := restoreMaxAge(spec)
	want := metav1.Condition{Type: ConditionCredentialFresh, Status: metav1.ConditionTrue, Reason: "Fresh", ObservedGeneration: policy.GetGeneration(),
		Message: fmt.Sprintf("The restore credential %s changed within restoreMaxAge (%s).", spec.Credentials.RestoreSecretRef.Name, limit)}
	age, err := l.credentialAge(ctx, spec)
	switch {
	case err != nil && transient(err):
		return err
	case err != nil:
		want.Status, want.Reason, want.Message = metav1.ConditionFalse, "Missing", clip(err.Error()+": no point of the policy restores")
	case age > limit:
		want.Status, want.Reason = metav1.ConditionFalse, "Stale"
		want.Message = fmt.Sprintf("The restore credential %s has not changed for longer than restoreMaxAge (%s), so it looks long-lived and no point of the policy restores: "+
			"it is meant to be minted for each run or every few hours.", spec.Credentials.RestoreSecretRef.Name, limit)
	}
	if err == nil && l.credential != nil {
		l.credential.Set(labels, age.Seconds())
	}
	var status struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	_ = api.Decode(policy.Object, &status, "status")
	if c := meta.FindStatusCondition(status.Conditions, want.Type); c != nil && c.Status == want.Status && c.Reason == want.Reason && c.Message == want.Message {
		return nil
	}
	want.LastTransitionTime = metav1.NewTime(l.Now().UTC())
	meta.SetStatusCondition(&status.Conditions, want)
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"conditions": status.Conditions}})
	if err != nil {
		return err
	}
	saved, err := l.Platform.Resource(Policies).Patch(ctx, policy.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-lister"}, "status")
	if err != nil {
		return fmt.Errorf("the status of ExternalPointPolicy %s: %w", policy.GetName(), err)
	}
	policy.Object = saved.Object
	return nil
}

func (l *Lister) pass(ctx context.Context, policy *unstructured.Unstructured) error {
	var spec listPolicy
	if err := api.Decode(policy.Object, &spec, "spec"); err != nil {
		return err
	}
	if err := l.freshness(ctx, policy, spec); err != nil {
		return err
	}
	every, err := api.ParseCadence(cmp.Or(spec.PollEvery, "15m"))
	if err != nil {
		return l.failed(ctx, policy, "pollEvery: "+err.Error())
	}
	running, err := l.recordEnded(ctx, policy)
	if err != nil {
		return err
	}
	// while a copy is not dealt with, the listing watches it: a poll every half minute, where the listing shows
	// copies, and the procedure's access action reads each copy whose stretch is open in between
	watching, err := l.watching(ctx, policy, spec)
	if err != nil {
		return err
	}
	if watching {
		every = min(every, copyWatchEvery)
		if err := l.readCopies(ctx, policy, spec); err != nil {
			return err
		}
	}
	// a poll is due once: the policy's status names the newest poll a Job was started for, which outlives the Job
	slot := l.Now().UTC().Truncate(every)
	last, _, _ := unstructured.NestedString(policy.Object, "status", "lastPoll")
	if running || last == stamp(slot) {
		return nil
	}
	job, files, err := l.build(ctx, policy, spec, listJobName(policy.GetName(), slot), "")
	if err != nil {
		return l.failed(ctx, policy, err.Error())
	}
	if _, err := l.start(ctx, job, files); err != nil {
		return err
	}
	return l.status(ctx, policy, map[string]any{"lastPoll": stamp(slot)})
}

// recordEnded records each of the policy's list Jobs and access Jobs that ended and is not recorded yet, in the order
// they ended, and reports whether a list Job still runs. The judgement of a copy's exposure calls it first, so it reads
// every listing and reading that ended before it, also one that ended after the lister's last pass.
func (l *Lister) recordEnded(ctx context.Context, policy *unstructured.Unstructured) (running bool, err error) {
	jobs, err := l.Kube.BatchV1().Jobs(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelExternalPolicy + "=" + policy.GetName()})
	if err != nil {
		return false, err
	}
	todo, err := l.endedAccess(ctx, policy.GetName())
	if err != nil {
		return false, err
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		done, ok := jobEnded(job)
		if !done {
			running = true
			continue
		}
		if job.Annotations[annotationListRecorded] == "" {
			todo = append(todo, endedJob{job: job, ok: ok})
		}
	}
	slices.SortStableFunc(todo, byEnd)
	for _, e := range todo {
		record := l.record
		if e.access {
			record = func(ctx context.Context, _ *unstructured.Unstructured, job *batch.Job, ok bool) error {
				return l.recordAccess(ctx, job, ok)
			}
		}
		if err := record(ctx, policy, e.job, e.ok); err != nil {
			return running, err
		}
	}
	return running, nil
}

// listJobName names a policy's list Job of one poll: a digest of the policy's name, since a Pod's name is a DNS
// label, and the poll's time.
func listJobName(policy string, slot time.Time) string {
	return fmt.Sprintf("yoink-list-%x", sha256.Sum256([]byte(policy)))[:22] + "-" + strings.ToLower(slot.Format("20060102t150405z"))
}

var sourceParameter = regexp.MustCompile(`\$\(source\.([A-Za-z][A-Za-z0-9_-]{0,62})\)`)

// expandSource replaces every $(source.<name>) of a value with the policy's parameter of that name.
// A step for each item of a list (each, its forEach.as) keeps $(each.<each>.<path>), which its program fills per item.
func expandSource(value string, source map[string]string, each string) (string, error) {
	var missing string
	out := sourceParameter.ReplaceAllStringFunc(value, func(m string) string {
		name := sourceParameter.FindStringSubmatch(m)[1]
		v, ok := source[name]
		if !ok {
			missing = name
		}
		return v
	})
	if missing != "" {
		return "", fmt.Errorf("the policy's source names no %q, which a list step reads as $(source.%s)", missing, missing)
	}
	rest := out
	if each != "" {
		rest = regexp.MustCompile(`\$\(each\.`+regexp.QuoteMeta(each)+`\.[A-Za-z0-9_.-]+\)`).ReplaceAllString(out, "")
	}
	if strings.Contains(rest, "$(") {
		if each != "" {
			return "", fmt.Errorf("a list step for each item reads only $(source.<name>) and $(each.%s.<path>), not %q", each, value)
		}
		return "", fmt.Errorf("a list step reads only $(source.<name>), not %q", value)
	}
	return out, nil
}

// procedure reads the procedure of External points a policy names.
func (l *Lister) procedure(ctx context.Context, spec listPolicy) (listProcedure, error) {
	var proc listProcedure
	if spec.ProcedureRef.Kind != "ClusterBackupProcedure" {
		return proc, errors.New("the policy names no ClusterBackupProcedure")
	}
	obj, err := l.Platform.Resource(ClusterProcedures).Get(ctx, spec.ProcedureRef.Name, metav1.GetOptions{})
	if err != nil {
		return proc, fmt.Errorf("the procedure %s: %w", spec.ProcedureRef.Name, err)
	}
	if err := api.Decode(obj.Object, &proc, "spec"); err != nil {
		return proc, err
	}
	if proc.Points != api.PointsExternal || len(proc.Actions.List) == 0 || proc.ExternalPoints == nil {
		return proc, fmt.Errorf("the procedure %s is none of External points with a list action", spec.ProcedureRef.Name)
	}
	return proc, nil
}

// build is the list Job of one poll of a policy, or of one Restore that lists the points again.
// image is the platform image its containers run, empty for the Lister's own (externalJob.PlatformImage).
func (l *Lister) build(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy, name, image string) (*batch.Job, map[string]string, error) {
	proc, err := l.procedure(ctx, spec)
	if err != nil {
		return nil, nil, err
	}
	credential := ""
	if c := spec.Credentials; c != nil {
		credential = c.SecretRef.Name
	}
	return l.job(ctx, externalJob{
		Name: name, Labels: map[string]string{LabelExternalPolicy: policy.GetName(), api.Key("component"): "list"},
		Action: "list", Steps: proc.Actions.List, Runtime: proc.RuntimeRef, Credential: credential, Command: "list-step",
		Plan:          func(_ int, step externalStep) (any, error) { return listStepPlan(step, spec.Source) },
		ReportCommand: "list-report", Report: listMapping(proc, spec), PlatformImage: image,
	})
}

// listStepPlan is what a list step runs: its arguments and environment with the policy's source filled in, and the
// failures it declares.
func listStepPlan(step externalStep, source map[string]string) (externalpoints.StepPlan, error) {
	plan := externalpoints.StepPlan{Stdout: step.Stdout.File, Env: map[string]string{}, ForEach: step.ForEach, Failures: step.Failures}
	if err := failure.CheckDeclared(step.Failures); err != nil {
		return plan, fmt.Errorf("a list step's failures: %w", err)
	}
	var each string
	if step.ForEach != nil {
		each = step.ForEach.As
	}
	for _, arg := range step.Exec {
		v, err := expandSource(arg, source, each)
		if err != nil {
			return plan, err
		}
		plan.Exec = append(plan.Exec, v)
	}
	for k, value := range step.Env {
		var err error
		if plan.Env[k], err = expandSource(value, source, each); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

// listMapping is the procedure's mapping of the listing with the policy's allowed addresses, by which the report
// judges whether a listed copy's access list restricts it.
func listMapping(proc listProcedure, spec listPolicy) externalpoints.Mapping {
	m := proc.ExternalPoints.Mapping
	if m.Copies != nil {
		copies := *m.Copies
		copies.AllowedAddresses = allowedAddresses(spec)
		m.Copies = &copies
	}
	return m
}

// externalJob is the Job of one action of a procedure of External points.
type externalJob struct {
	Name   string
	Labels map[string]string
	// Action names the steps' containers (<action>-<n>) and the action in an error.
	Action  string
	Steps   []externalStep
	Runtime externalRef
	// Credential is the Secret of the namespace for external points whose keys are every step's environment; none
	// when empty.
	Credential string
	// Command is the platform program's command that starts a step's tool, Plan the plan it reads for a step.
	Command string
	Plan    func(i int, step externalStep) (any, error)
	// StepEnv are further variables of a step's container, from Secrets of the Job's own.
	StepEnv func(step externalStep) []core.EnvVar
	// Inspect is the step that runs right before each step Guarded holds for, as container inspect-<n> before step n,
	// with InspectPlan's plan for it.
	Inspect     *externalStep
	Guarded     func(step externalStep) bool
	InspectPlan func(i int) (any, error)
	// After are the containers that run right after step i's, before the next step's inspect: a restore's hold.
	After func(i int, step externalStep) ([]core.Container, error)
	// ReportCommand ends the Job with the report it prints from Report; the report's container holds no credential.
	ReportCommand string
	Report        any
	// PlatformImage is the platform image whose program the Job's containers run, repository@sha256: a change test's
	// (its spec.changeTest.stepImage); empty, the Lister's own.
	PlatformImage string
}

// job builds an action's Job: a container that installs the platform's program, one container per step in the image
// its runtime declares by digest, and a last container that reports.
func (l *Lister) job(ctx context.Context, j externalJob) (*batch.Job, map[string]string, error) {
	yes, no := true, false
	user := StepUser
	backoff, ttl := int32(0), finishedJobTTL
	deadline := int64(l.Deadline/time.Second) * int64(len(j.Steps)+1)
	workSize := resource.MustParse("512Mi")
	volumes := []core.Volume{
		{Name: "tools", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
		{Name: "tmp", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}},
		{Name: "work", VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{SizeLimit: &workSize}}},
	}
	inits := []core.Container{{
		Name: dispatch.InstallContainer, Image: cmp.Or(j.PlatformImage, l.PlatformImage), Command: []string{"/yoink"}, Args: []string{"install", toolsPath + "/yoink"},
		SecurityContext: restrictedContainer(), Resources: installResources,
		VolumeMounts: []core.VolumeMount{{Name: "tools", MountPath: toolsPath}},
	}}
	files := map[string]string{}
	var credential []core.EnvFromSource
	if j.Credential != "" {
		credential = []core.EnvFromSource{{SecretRef: &core.SecretEnvSource{LocalObjectReference: core.LocalObjectReference{Name: j.Credential}, Optional: &no}}}
	}
	container := func(name string, step externalStep, plan any, extra []core.EnvVar) error {
		ref := j.Runtime
		if step.RuntimeRef != nil {
			ref = *step.RuntimeRef
		}
		image, runAs, rtFiles, err := l.runtime(ctx, ref.Kind, ref.Name)
		if err != nil {
			return err
		}
		resources := l.Resources
		if step.Resources != nil {
			if resources, err = step.Resources.Requirements(); err != nil {
				return fmt.Errorf("%s's resources: %w", name, err)
			}
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		mounts := []core.VolumeMount{{Name: "tools", MountPath: toolsPath, ReadOnly: true}, {Name: "tmp", MountPath: "/tmp"}, {Name: "work", MountPath: "/work"}}
		for k, p := range step.WritablePaths {
			volume := fmt.Sprintf("writable-%d-%d", len(inits), k)
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{EmptyDir: &core.EmptyDirVolumeSource{}}})
			mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: p})
		}
		if rtFiles != nil && len(rtFiles.Items) > 0 {
			// the runtime's files, read-only at its path, from the Job's own ConfigMap (start)
			mode := int32(0o555)
			items := make([]core.KeyToPath, 0, len(rtFiles.Items))
			for _, file := range slices.Sorted(maps.Keys(rtFiles.Items)) {
				files[FileKey(name, file)] = rtFiles.Items[file]
				items = append(items, core.KeyToPath{Key: FileKey(name, file), Path: file})
			}
			volume := fmt.Sprintf("files-%d", len(inits))
			volumes = append(volumes, core.Volume{Name: volume, VolumeSource: core.VolumeSource{ConfigMap: &core.ConfigMapVolumeSource{
				LocalObjectReference: core.LocalObjectReference{Name: j.Name}, Items: items, DefaultMode: &mode,
			}}})
			mounts = append(mounts, core.VolumeMount{Name: volume, MountPath: rtFiles.MountPath, ReadOnly: true})
		}
		env := append([]core.EnvVar{{Name: ListPlanEnv, Value: string(raw)}}, extra...)
		inits = append(inits, core.Container{
			Name: name, Image: image, Command: []string{toolsPath + "/yoink"}, Args: []string{j.Command},
			Env: env, EnvFrom: credential, VolumeMounts: mounts,
			SecurityContext: ContainerSecurity(runAs, nil), Resources: resources,
			// a list step that fails leaves why and its declared class here (externalFailure)
			TerminationMessagePath: core.TerminationMessagePathDefault, TerminationMessagePolicy: core.TerminationMessageReadFile,
		})
		return nil
	}
	for i, step := range j.Steps {
		plan, err := j.Plan(i, step)
		if err != nil {
			return nil, nil, err
		}
		if j.Inspect != nil && j.Guarded(step) {
			// right before the step, the object its copy's ID names at the points' maker is read again
			guard, err := j.InspectPlan(i)
			if err != nil {
				return nil, nil, err
			}
			if err := container(fmt.Sprintf("inspect-%d", i+1), *j.Inspect, guard, nil); err != nil {
				return nil, nil, err
			}
		}
		var extra []core.EnvVar
		if j.StepEnv != nil {
			extra = j.StepEnv(step)
		}
		if err := container(fmt.Sprintf("%s-%d", j.Action, i+1), step, plan, extra); err != nil {
			return nil, nil, err
		}
		if j.After != nil {
			after, err := j.After(i, step)
			if err != nil {
				return nil, nil, err
			}
			inits = append(inits, after...)
		}
	}
	report, err := json.Marshal(j.Report)
	if err != nil {
		return nil, nil, err
	}
	// a Job whose steps read files starts suspended, until start made their ConfigMap
	suspend := len(files) > 0
	return &batch.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Namespace: l.Namespace, Name: j.Name, Labels: j.Labels},
		Spec: batch.JobSpec{
			BackoffLimit: &backoff, ActiveDeadlineSeconds: &deadline, TTLSecondsAfterFinished: &ttl, Suspend: &suspend,
			Template: core.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: j.Labels},
				Spec: core.PodSpec{
					RestartPolicy: core.RestartPolicyNever, ServiceAccountName: ListServiceAccount, AutomountServiceAccountToken: &no,
					EnableServiceLinks: &no,
					SecurityContext: &core.PodSecurityContext{
						RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user, FSGroup: &user,
						SeccompProfile: &core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: inits,
					// the report holds no credential
					Containers: []core.Container{{
						Name: listReportContainer, Image: cmp.Or(j.PlatformImage, l.PlatformImage), Command: []string{"/yoink"}, Args: []string{j.ReportCommand},
						Env:             []core.EnvVar{{Name: ListPlanEnv, Value: string(report)}},
						SecurityContext: restrictedContainer(), Resources: CheckResources,
						VolumeMounts: []core.VolumeMount{{Name: "work", MountPath: "/work", ReadOnly: true}},
					}},
					Volumes: volumes,
				},
			},
		},
	}, files, nil
}

// runtime is the image a cluster runtime declares, by digest, the user it names (0 for the step user) and the files it
// adds to its steps.
func (l *Lister) runtime(ctx context.Context, kind, name string) (string, int64, *procedure.Files, error) {
	if kind != "ClusterBackupRuntime" {
		return "", 0, nil, fmt.Errorf("a list step runs in a ClusterBackupRuntime, not in %s %s", kind, name)
	}
	rt, err := l.Platform.Resource(Runtimes).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", 0, nil, fmt.Errorf("the runtime %s: %w", name, err)
	}
	var spec struct {
		Image struct {
			Digest string `json:"digest"`
		} `json:"image"`
		User  *int64 `json:"user"`
		Files *struct {
			MountPath string            `json:"mountPath"`
			Items     map[string]string `json:"items"`
		} `json:"files"`
	}
	if err := api.Decode(rt.Object, &spec, "spec"); err != nil {
		return "", 0, nil, err
	}
	image, err := runtimeImage(ctx, []*unstructured.Unstructured{rt}, spec.Image.Digest, nil)
	if err != nil {
		return "", 0, nil, fmt.Errorf("the runtime %s: %w", name, err)
	}
	var files *procedure.Files
	if f := spec.Files; f != nil && len(f.Items) > 0 {
		files = &procedure.Files{MountPath: f.MountPath, Items: f.Items}
	}
	if spec.User != nil {
		if *spec.User < 1 {
			return "", 0, nil, fmt.Errorf("the runtime %s names no non-root user", name)
		}
		return image, *spec.User, files, nil
	}
	return image, 0, files, nil
}

// record records a finished list Job's outcome, the listing or why there is none, and marks the Job as recorded.
func (l *Lister) record(ctx context.Context, policy *unstructured.Unstructured, job *batch.Job, ok bool) error {
	pods, err := l.Kube.CoreV1().Pods(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.Name})
	if err != nil {
		return err
	}
	var listing externalpoints.Listing
	message := ""
	switch {
	case !ok:
		message = listFailure(job, pods.Items)
	case len(pods.Items) == 0:
		message = "the list Job's Pod is gone before its listing was read"
	default:
		log, err := l.log(ctx, pods.Items[0].Name, listReportContainer)
		if err != nil {
			return err
		}
		listing, err = externalpoints.ReadReport(io.LimitReader(log, maxListReport))
		log.Close()
		if err != nil {
			message = err.Error()
		}
	}
	if message != "" {
		err = l.failed(ctx, policy, message)
	} else if err = l.apply(ctx, policy, listing, ended(job)); err == nil {
		err = l.observe(ctx, policy, listing, ended(job))
	}
	if err != nil {
		return err
	}
	copy := job.DeepCopy()
	if copy.Annotations == nil {
		copy.Annotations = map[string]string{}
	}
	copy.Annotations[annotationListRecorded] = stamp(l.Now())
	_, err = l.Kube.BatchV1().Jobs(l.Namespace).Update(ctx, copy, metav1.UpdateOptions{})
	return err
}

// ended is when a Job ended: its completion time, or its condition's.
func ended(job *batch.Job) time.Time {
	if job.Status.CompletionTime != nil {
		return job.Status.CompletionTime.Time
	}
	for _, c := range job.Status.Conditions {
		if c.Status == core.ConditionTrue && (c.Type == batch.JobComplete || c.Type == batch.JobFailed) {
			return c.LastTransitionTime.Time
		}
	}
	return job.CreationTimestamp.Time
}

// listFailure says why a list Job failed: the container that ended it with its exit code, else the Job's own reason.
func listFailure(job *batch.Job, pods []core.Pod) string {
	for _, pod := range pods {
		for _, c := range append(slices.Clone(pod.Status.InitContainerStatuses), pod.Status.ContainerStatuses...) {
			if t := c.State.Terminated; t != nil && t.ExitCode != 0 {
				what := "list step " + strings.TrimPrefix(c.Name, "list-")
				switch c.Name {
				case listReportContainer:
					what = "the listing's report"
				case dispatch.InstallContainer:
					what = "the install of the program"
				}
				return clip(fmt.Sprintf("%s failed with exit code %d (%s): its log in Pod %s says why", what, t.ExitCode, cmp.Or(t.Reason, "Error"), pod.Name))
			}
		}
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batch.JobFailed && c.Status == core.ConditionTrue {
			return clip(fmt.Sprintf("the list Job failed: %s: %s", c.Reason, c.Message))
		}
	}
	return "the list Job failed"
}

func (l *Lister) log(ctx context.Context, pod, container string) (io.ReadCloser, error) {
	if l.Logs != nil {
		return l.Logs(ctx, l.Namespace, pod, container)
	}
	return l.Kube.CoreV1().Pods(l.Namespace).GetLogs(pod, &core.PodLogOptions{Container: container}).Stream(ctx)
}

// dataSets are the External DataSets whose points the policy's listing holds.
func (l *Lister) dataSets(ctx context.Context, policy string) ([]unstructured.Unstructured, error) {
	sets, err := l.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{LabelSelector: LabelExternalPolicy + "=" + policy})
	if err != nil {
		return nil, fmt.Errorf("list DataSets: %w", err)
	}
	var out []unstructured.Unstructured
	for _, ds := range sets.Items {
		if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points == api.PointsExternal {
			out = append(out, ds)
		}
	}
	return out, nil
}

// cadence writes a duration as the platform's cadences are written (30m, 1h, 14d); "" for none.
func cadence(d time.Duration) string {
	switch {
	case d < time.Minute:
		return ""
	case d%(24*time.Hour) == 0:
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	}
	return fmt.Sprintf("%dm", d/time.Minute)
}

// apply records a listing: each of the policy's DataSets' status.external from the points of its resource, the
// listing itself in the policy's ConfigMap, and the policy's status.
func (l *Lister) apply(ctx context.Context, policy *unstructured.Unstructured, listing externalpoints.Listing, at time.Time) error {
	sets, err := l.dataSets(ctx, policy.GetName())
	if err != nil {
		return err
	}
	totals, err := l.keep(ctx, policy.GetName(), listing, sets, at)
	if err != nil {
		return err
	}
	resources := make([]string, 0, len(sets))
	for i := range sets {
		if id := sets[i].GetAnnotations()[AnnotationExternalResource]; id != "" {
			resources = append(resources, id)
		}
	}
	summaries := listing.Summaries(resources)
	var errs []error
	for i := range sets {
		ds := &sets[i]
		id := ds.GetAnnotations()[AnnotationExternalResource]
		before := externalOf(ds)
		if id == "" {
			before.ListError = "the data set's store names no resource yet, so none of the listing's points are known to be its"
			errs = append(errs, recordExternal(ctx, l.Platform, ds, before))
			continue
		}
		s := summaries[id]
		now := externalStatus{LastListed: stamp(at), Newest: stamp(s.Newest), NewestPoint: s.NewestID, Oldest: stamp(s.Oldest), Points: int64(s.Points), StoredBytes: s.StoredBytes,
			RemovedEarly: max(before.RemovedEarly, totals[removalKey(ds)]), Resource: &externalResource{ID: id, Location: s.Location}}
		now.LastRemovedEarly = before.LastRemovedEarly
		if now.RemovedEarly > before.RemovedEarly {
			now.LastRemovedEarly = stamp(at)
		}
		if sch := s.Schedule; sch != nil {
			now.Schedule = &externalSchedule{Disabled: sch.Disabled, Every: cadence(sch.Every), Retention: cadence(sch.Retention)}
		}
		errs = append(errs, recordExternal(ctx, l.Platform, ds, now))
	}
	if l.up != nil {
		l.up.Set(map[string]string{"source": policy.GetName()}, 1)
		l.listed.Set(map[string]string{"source": policy.GetName()}, float64(at.Unix()))
		l.unattributed.Set(map[string]string{"source": policy.GetName()}, float64(listing.Unattributed))
	}
	if listing.Unattributed > 0 && l.Log != nil {
		l.Log.Info("listing holds points of no resource", "policy", policy.GetName(), "points", len(listing.Points), "unattributed", listing.Unattributed)
	}
	errs = append(errs, l.status(ctx, policy, map[string]any{"lastListed": stamp(at), "points": int64(len(listing.Points)),
		"unattributedPoints": int64(listing.Unattributed), "listError": nil}))
	return errors.Join(errs...)
}

// externalOf is a DataSet's status.external as it stands.
func externalOf(ds *unstructured.Unstructured) externalStatus {
	var st externalStatus
	if raw, found, _ := unstructured.NestedMap(ds.Object, "status", "external"); found {
		_ = api.Decode(map[string]any{"external": raw}, &st, "external")
	}
	return st
}

// failed records why a policy's newest listing failed, on the policy and on each of its DataSets, which keep what the
// last successful listing showed: a failed listing is no finding of an empty one.
func (l *Lister) failed(ctx context.Context, policy *unstructured.Unstructured, message string) error {
	message = clip(message)
	if len(message) > maxListError {
		message = message[:maxListError]
	}
	sets, err := l.dataSets(ctx, policy.GetName())
	if err != nil {
		return err
	}
	var errs []error
	for i := range sets {
		st := externalOf(&sets[i])
		st.ListError = message
		errs = append(errs, recordExternal(ctx, l.Platform, &sets[i], st))
	}
	if l.up != nil {
		l.up.Set(map[string]string{"source": policy.GetName()}, 0)
	}
	errs = append(errs, l.status(ctx, policy, map[string]any{"listError": message}))
	return errors.Join(errs...)
}

// status merges fields into a policy's status when they differ from what it holds.
func (l *Lister) status(ctx context.Context, policy *unstructured.Unstructured, fields map[string]any) error {
	before, _, _ := unstructured.NestedMap(policy.Object, "status")
	same := before["observedGeneration"] == policy.GetGeneration()
	for k, v := range fields {
		same = same && (before[k] == v || (v == nil && before[k] == nil))
	}
	if same {
		return nil
	}
	fields["observedGeneration"] = policy.GetGeneration()
	patch, err := json.Marshal(map[string]any{"status": fields})
	if err != nil {
		return err
	}
	saved, err := l.Platform.Resource(Policies).Patch(ctx, policy.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-lister"}, "status")
	if err != nil {
		return fmt.Errorf("the status of ExternalPointPolicy %s: %w", policy.GetName(), err)
	}
	policy.Object = saved.Object
	return nil
}

// listingName names a policy's listing in the journal.
func listingName(policy string) string {
	return fmt.Sprintf("yoink-external-points-%x", sha256.Sum256([]byte(policy)))[:42]
}

// removalKey ties a removal count to the enrolled DataSet and its resource. Recreating the DataSet or
// rebinding its store must not apply another enrollment's pending count.
func removalKey(ds *unstructured.Unstructured) string {
	return ds.GetNamespace() + "/" + ds.GetName() + "/" + string(ds.GetUID()) + "/" + ds.GetAnnotations()[AnnotationExternalResource]
}

// missingPoint is a point a listing lacked before its expiry, and when that listing ended. A maker's listing comes in
// pages, so a point it deletes on an earlier page while the listing runs shifts a later one past the page it was on,
// and that listing lacks a point its maker still holds (2026-12-13: single hourly snapshots of four stores, each still
// at the provider, counted as removed early). A point counts as removed early only once a later listing lacks it
// too, while it has not expired yet; one a later listing holds again was never removed.
type missingPoint struct {
	externalpoints.Point
	Missed time.Time `json:"missed"`
}

// keep publishes the points and their resulting removal totals in one journal write. Replaying a listing
// returns the same targets, even if only some of its DataSet status writes succeeded on the first attempt: the same
// listing recorded again confirms no point it lacks, only a later one does.
func (l *Lister) keep(ctx context.Context, policy string, listing externalpoints.Listing, sets []unstructured.Unstructured, at time.Time) (map[string]int64, error) {
	points := slices.Clone(listing.Points)
	slices.SortFunc(points, func(a, b externalpoints.Point) int { return cmp.Compare(a.ID, b.ID) })
	if points == nil {
		points = []externalpoints.Point{}
	}
	raw, err := json.Marshal(points)
	if err != nil {
		return nil, err
	}
	sum := digest(raw)
	maps := l.Kube.CoreV1().ConfigMaps(l.Journal)
	cm, err := maps.Get(ctx, listingName(policy), metav1.GetOptions{})
	first := apierrors.IsNotFound(err)
	if err != nil && !first {
		return nil, err
	}
	var missing []missingPoint
	if !first {
		if err := unpackJSON(cm.BinaryData[missingKey], &missing); err != nil {
			missing = nil // missing points that cannot be read back are never confirmed
		}
	}
	if first {
		cm = &core.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: l.Journal, Name: listingName(policy), Labels: map[string]string{LabelExternalPolicy: policy}}}
	} else if cm.Annotations[annotationListingDigest] == sum && !slices.ContainsFunc(missing, func(m missingPoint) bool { return m.Missed.Before(at) }) {
		var totals map[string]int64
		if err := unpackJSON(cm.BinaryData[removalTotalsKey], &totals); err != nil {
			return nil, fmt.Errorf("read early removal counts: %w", err)
		}
		return totals, nil
	}
	var previous []externalpoints.Point
	if err := unpackJSON(cm.BinaryData[listingKey], &previous); err != nil {
		previous = nil // a listing that cannot be read back tells nothing of what was removed
	}
	held := map[string]bool{}
	for _, p := range points {
		held[p.ID] = true
	}
	removed := map[string]int64{}
	var pending []missingPoint
	for _, m := range missing {
		switch {
		case held[m.ID]:
			// a later listing holds it again: it was skipped, not removed
		case !m.Missed.Before(at):
			pending = append(pending, m) // the same listing again
		case m.Expires.After(at):
			removed[m.Resource]++
		}
	}
	for _, p := range externalpoints.RemovedEarly(previous, points, at) {
		if !slices.ContainsFunc(pending, func(m missingPoint) bool { return m.ID == p.ID }) {
			pending = append(pending, missingPoint{Point: p, Missed: at})
		}
	}
	totals := map[string]int64{}
	for i := range sets {
		ds := &sets[i]
		if n := removed[ds.GetAnnotations()[AnnotationExternalResource]]; n > 0 {
			totals[removalKey(ds)] = externalOf(ds).RemovedEarly + n
		}
	}
	packed, err := packJSON(raw)
	if err != nil {
		return nil, err
	}
	copy := cm.DeepCopy()
	if copy.Annotations == nil {
		copy.Annotations = map[string]string{}
	}
	copy.Annotations[annotationListingDigest] = sum
	copy.BinaryData = map[string][]byte{listingKey: packed}
	if len(pending) > 0 {
		raw, err := json.Marshal(pending)
		if err != nil {
			return nil, err
		}
		if copy.BinaryData[missingKey], err = packJSON(raw); err != nil {
			return nil, err
		}
	}
	if len(totals) > 0 {
		raw, err := json.Marshal(totals)
		if err != nil {
			return nil, err
		}
		copy.BinaryData[removalTotalsKey], err = packJSON(raw)
		if err != nil {
			return nil, err
		}
	}
	if first {
		_, err = maps.Create(ctx, copy, metav1.CreateOptions{})
	} else {
		_, err = maps.Update(ctx, copy, metav1.UpdateOptions{})
	}
	return totals, err
}

// Register registers the listings' families: whether each policy's newest listing succeeded, when the last one did,
// and the points that left a listing before the time their maker said they expire.
func (l *Lister) Register(reg *metrics.Registry) {
	l.up = reg.New("yoink_external_list_up", "gauge", "Whether the newest listing of an ExternalPointPolicy's points succeeded (1) or failed (0), by source (the policy).")
	l.unattributed = reg.New("yoink_external_points_unattributed", "gauge", "The points of an ExternalPointPolicy's newest successful listing that name no resource, by source (the policy): points of a store their maker deleted, which belong to no data set.")
	l.listed = reg.New("yoink_external_list_timestamp_seconds", "gauge", "When an ExternalPointPolicy's points were last listed with success, by source (the policy).")
	l.removed = reg.New("yoink_external_points_removed_early_total", "counter", "External points of a data set that left their listing before the time their maker said they expire.")
	l.disabled = reg.New("yoink_external_schedule_disabled", "gauge", "Whether the maker of a data set's external points has its schedule switched off (1), as the newest listing reported it.")
	l.credential = reg.New("yoink_external_restore_credential_age_seconds", "gauge", "The time since an ExternalPointPolicy's restore credential last changed, by source (the policy): the credential is meant to be minted for each run or every few hours.")
	l.unreleased = reg.New("yoink_external_copies_unreleased", "gauge", "The Restores of a data set's external points that left a copy at the points' maker which is not released.")
	l.public = reg.New("yoink_external_copies_public", "gauge", "The copies restores of a data set's external points made that are not shown reachable only privately: from the start of the restore steps until a step shows the copy private, it is released, or none was made.")
	l.publicSeconds = reg.New("yoink_external_copy_public_seconds", "gauge", "How long the data set's oldest copy that is not shown reachable only privately has counted as public; 0 without one.")
	l.exposedSeconds = reg.New("yoink_external_copy_exposed_seconds", "gauge", "How long the data set's oldest copy has been shown admitting addresses beyond its allowed ones by its steps' own state (externalPoints.copy.state.public without the restriction), with no later state showing it private or restricted; 0 without one, such as while a copy is provisioned without an endpoint. A Restore's exposedSeconds sums the same stretches.")
	l.exposedSince = reg.New("yoink_external_copy_exposed_since_timestamp_seconds", "gauge", "When the data set's oldest exposed copy began to admit addresses beyond its allowed ones, as yoink_external_copy_exposed_seconds counts it, in Unix seconds; no series without one. An alert on time() minus it ages the stretch itself, between the coordinator's passes.")
	l.info = reg.New("yoink_external_dataset_info", "gauge", "1 per data set whose external points a policy lists, with the points' location and the policy as source: joins a data set's series to yoink_external_list_up.")
}

// copyWatchEvery is how often a policy's listing runs while a copy its restores made is not dealt with: it reads only
// the points' maker's listing, so a copy open beyond its allowed addresses is seen within half a minute.
const copyWatchEvery = 30 * time.Second

// watching reports whether the policy's listing watches copies: its procedure's listing shows them, and one of its
// DataSets has a copy that is not dealt with, from the start of its restore steps until it is gone.
func (l *Lister) watching(ctx context.Context, policy *unstructured.Unstructured, spec listPolicy) (bool, error) {
	sets, err := l.dataSets(ctx, policy.GetName())
	if err != nil {
		return false, err
	}
	open := slices.ContainsFunc(sets, func(ds unstructured.Unstructured) bool {
		copies, _, _ := unstructured.NestedSlice(ds.Object, "status", "external", "openCopies")
		return len(copies) > 0
	})
	if !open {
		return false, nil
	}
	proc, err := l.procedure(ctx, spec)
	if err != nil {
		return false, nil // a procedure that does not read is the poll's own failure to report
	}
	return proc.ExternalPoints != nil && proc.ExternalPoints.Copies != nil, nil
}

// observe records what a listing at time at showed of the copies in the ledger of each of the policy's DataSets that
// has copies not dealt with, where the procedure's listing shows copies.
func (l *Lister) observe(ctx context.Context, policy *unstructured.Unstructured, listing externalpoints.Listing, at time.Time) error {
	var spec listPolicy
	if err := api.Decode(policy.Object, &spec, "spec"); err != nil {
		return err
	}
	if watching, err := l.watching(ctx, policy, spec); err != nil || !watching {
		return err
	}
	sets, err := l.dataSets(ctx, policy.GetName())
	if err != nil {
		return err
	}
	var errs []error
	for i := range sets {
		ds := &sets[i]
		if copies, _, _ := unstructured.NestedSlice(ds.Object, "status", "external", "openCopies"); len(copies) == 0 {
			continue
		}
		errs = append(errs, observeCopies(ctx, l.Kube, l.Platform, l.Journal, ds.GetNamespace(), ds.GetName(), listing.Copies, at))
	}
	return errors.Join(errs...)
}

// start creates an action's Job and, when its steps read their runtimes' files, the ConfigMap of the Job's name that
// holds them, owned by the Job so that it goes with it, and only then lets the suspended Job run. A Job that exists
// already is started the same way, should an earlier pass have stopped between the two; one that runs is left as it is.
func (l *Lister) start(ctx context.Context, job *batch.Job, files map[string]string) (*batch.Job, error) {
	jobs := l.Kube.BatchV1().Jobs(l.Namespace)
	job.Spec.Template.Spec.PriorityClassName = l.WorkloadPriorityClassName
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = jobs.Get(ctx, job.Name, metav1.GetOptions{})
	}
	if err != nil {
		return nil, err
	}
	return l.resume(ctx, created, files)
}

// resume makes a suspended Job's ConfigMap of files and lets the Job run.
func (l *Lister) resume(ctx context.Context, job *batch.Job, files map[string]string) (*batch.Job, error) {
	if job.Spec.Suspend == nil || !*job.Spec.Suspend || len(files) == 0 {
		return job, nil
	}
	yes := true
	cm := &core.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: job.Namespace, Name: job.Name, Labels: map[string]string{api.Key("component"): "external-step-files"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &yes}}},
		Data: files, Immutable: &yes,
	}
	if _, err := l.Kube.CoreV1().ConfigMaps(job.Namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	no := false
	job.Spec.Suspend = &no
	return l.Kube.BatchV1().Jobs(job.Namespace).Update(ctx, job, metav1.UpdateOptions{})
}
