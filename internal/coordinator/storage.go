package coordinator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/quota"
	"github.com/Yoink-Backup/yoink/internal/store"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/record"
)

// Quotas are the admin's BackupQuotas.
var Quotas = api.BackupQuotas

// The classes of a place that holds a data set's bytes: Sealed for the platform's own repositories, which quotas
// count, and External for points the platform observes but did not make, which count toward no quota.
const (
	ClassSealed   = "Sealed"
	ClassExternal = "External"
)

// The defaults of a Storage: how often it evaluates, how old a measurement may be for a quota to refuse on it, and
// how far a status's measured time may lag before it alone is worth a write.
const (
	StorageEvery  = time.Minute
	StorageMaxAge = 3 * time.Hour
	measuredLag   = 30 * time.Minute
)

// Storage turns the age reader's measurements into each DataSet's status.storage and each BackupQuota's status, serves
// the quotas' metrics and says which data sets' captures an exceeded quota refuses. It also records what the reader
// observed of an External data set's source in the DataSet's status.external, since the reader writes nothing.
//
// A quota refuses only on a measurement no older than MaxAge: when the reader cannot measure, backups go on and the
// alerts on stale sizes say so. Nothing is ever deleted.
type Storage struct {
	Platform dynamic.Interface
	// Findings reads the age reader's last poll (ReaderFindings).
	Findings func(context.Context) (api.Findings, error)
	Now      func() time.Time
	// Every is the shortest time between two evaluations, MaxAge the oldest measurement a refusal may rest on; zero
	// takes StorageEvery and StorageMaxAge.
	Every, MaxAge time.Duration
	// Events reports a refusal's start and a quota's change of state; nil reports none.
	Events record.EventRecorder
	// Log says once when the pass waits for the age reader's first poll; nil says nothing.
	Log *slog.Logger

	limit, used, projected, refusing, evaluated, pending *metrics.Family

	mu      sync.Mutex
	last    time.Time         // the last evaluation's start
	refused map[string]string // namespace/name => why its captures are refused, as of the last evaluation
	until   time.Time         // when the last evaluation's refusals lapse
	waiting bool              // the last pass waited for the age reader's first poll
}

// ErrNotPolled is what ReaderFindings returns while the age reader has not finished its first poll: no findings yet,
// which the storage pass waits for instead of failing.
var ErrNotPolled = errors.New("the age reader has not finished its first poll")

// ReaderFindings reads the age reader's findings from its address (http://<host>:<port>).
func ReaderFindings(base string, client *http.Client) func(context.Context) (api.Findings, error) {
	return func(ctx context.Context) (api.Findings, error) {
		var f api.Findings
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(base, "/")+api.FindingsPath, nil)
		if err != nil {
			return f, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return f, fmt.Errorf("the age reader's findings: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get(api.FindingsStateHeader) == api.FindingsNotPolled {
			return f, fmt.Errorf("the age reader's findings: %w", ErrNotPolled)
		}
		if resp.StatusCode != http.StatusOK {
			return f, fmt.Errorf("the age reader's findings: %s", resp.Status)
		}
		if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
			return f, fmt.Errorf("the age reader's findings: %w", err)
		}
		return f, nil
	}
}

// Register registers the quotas' families. Their labels are the same on each: the level (cluster, namespace or
// dataset), the BackupQuota's name (empty for a data set's own), the namespace (empty for the cluster) and the data
// set as <namespace>/<name> (only for its own quota).
func (s *Storage) Register(reg *metrics.Registry) {
	s.limit = reg.New("yoink_quota_limit_bytes", "gauge", "A storage quota's limit: the stored bytes its scope may hold, by level, quota, namespace and data set.")
	s.used = reg.New("yoink_quota_used_bytes", "gauge", "The stored bytes the platform's repositories hold of a quota's scope, all copies at all sites.")
	s.projected = reg.New("yoink_quota_projected_bytes", "gauge", "The stored bytes a quota's scope is expected to hold once as much expires as is written.")
	s.refusing = reg.New("yoink_quota_refusing", "gauge", "1 while a quota refuses new captures in its scope: its enforcement is Refuse and it is exceeded.")
	s.evaluated = reg.New("yoink_quota_evaluated_timestamp_seconds", "gauge", "When the coordinator last evaluated the storage quotas against the age reader's measurements.")
	s.pending = reg.New("yoink_quota_pending", "gauge", "1 while the coordinator waits for the age reader's first poll before it evaluates the storage quotas, 0 once it evaluated them.")
}

// CaptureRefused says why the platform refuses a new capture of the data set now, "" when it does not: no quota that
// refuses is exceeded, or the measurement the refusal rested on is too old to refuse on.
func (s *Storage) CaptureRefused(namespace, name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.Now().Before(s.until) {
		return ""
	}
	return s.refused[namespace+"/"+name]
}

// quotaSpec is what the pass reads of a BackupQuota, or of a DataSet's own quota.
type quotaSpec struct {
	Scope       string            `json:"scope"`
	Namespaces  []string          `json:"namespaces"`
	StoredBytes resource.Quantity `json:"storedBytes"`
	Enforcement string            `json:"enforcement"`
}

// storageStatus is a DataSet's status.storage as the pass writes it (v1alpha2.DataSetStorage).
type storageStatus struct {
	Measured       string            `json:"measured,omitempty"`
	StoredBytes    int64             `json:"storedBytes"`
	LogicalBytes   int64             `json:"logicalBytes,omitempty"`
	ProjectedBytes int64             `json:"projectedBytes"`
	Locations      []storageLocation `json:"locations,omitempty"`
	Quotas         []storageQuota    `json:"quotas,omitempty"`
	CaptureRefused string            `json:"captureRefused,omitempty"`
}

type storageLocation struct {
	Name           string `json:"name"`
	Repository     string `json:"repository,omitempty"`
	Class          string `json:"class"`
	StoredBytes    int64  `json:"storedBytes"`
	LogicalBytes   int64  `json:"logicalBytes,omitempty"`
	ProjectedBytes int64  `json:"projectedBytes,omitempty"`
	Measured       string `json:"measured,omitempty"`
}

type storageQuota struct {
	Level          string `json:"level"`
	Name           string `json:"name,omitempty"`
	LimitBytes     int64  `json:"limitBytes"`
	UsedBytes      int64  `json:"usedBytes"`
	ProjectedBytes int64  `json:"projectedBytes"`
	Enforcement    string `json:"enforcement"`
	State          string `json:"state"`
	Binding        bool   `json:"binding,omitempty"`
}

// quotaStatus is a BackupQuota's status as the pass writes it (v1alpha2.BackupQuotaStatus).
type quotaStatus struct {
	ObservedGeneration int64        `json:"observedGeneration,omitempty"`
	Measured           string       `json:"measured,omitempty"`
	State              string       `json:"state,omitempty"`
	Scopes             []quotaScope `json:"scopes,omitempty"`
}

type quotaScope struct {
	Namespace      string `json:"namespace,omitempty"`
	UsedBytes      int64  `json:"usedBytes"`
	ProjectedBytes int64  `json:"projectedBytes"`
	DataSets       int    `json:"dataSets"`
	State          string `json:"state"`
	Refusing       bool   `json:"refusing,omitempty"`
}

// ExternalLocation is the place of an External data set's points with their size, as whoever lists them reports it
// in the DataSet's status.external (storedBytes, and the place in resource.location): the one way sizes of points the
// platform did not make enter a data set's storage. ok is false for a data set that reports no size.
func ExternalLocation(ds *unstructured.Unstructured) (location string, storedBytes int64, ok bool) {
	storedBytes, ok, err := unstructured.NestedInt64(ds.Object, "status", "external", "storedBytes")
	if err != nil || !ok {
		return "", 0, false
	}
	location, _, _ = unstructured.NestedString(ds.Object, "status", "external", "resource", "location")
	return cmp.Or(location, "external"), storedBytes, true
}

// Pass evaluates the quotas once, unless the last evaluation is younger than Every. A failed read of the findings
// leaves every status and series as it was: the evaluation's time then stands still, which its alert sees. A reader
// that has not finished its first poll is no failure: the pass waits for it (yoink_quota_pending 1) and evaluates
// nothing until then.
func (s *Storage) Pass(ctx context.Context) error {
	now := s.Now()
	s.mu.Lock()
	wait := !s.last.IsZero() && now.Sub(s.last) < cmp.Or(s.Every, StorageEvery)
	s.mu.Unlock()
	if wait {
		return nil
	}
	findings, err := s.Findings(ctx)
	if errors.Is(err, ErrNotPolled) {
		s.wait()
		return nil
	}
	if err != nil {
		return err
	}
	sets, err := s.Platform.Resource(BoundSets).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list DataSets: %w", err)
	}
	declared, err := s.Platform.Resource(Quotas).List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list BackupQuotas: %w", err)
	}
	var errs []error
	var quotas []quota.Quota
	for _, q := range declared.Items {
		var spec quotaSpec
		if err := api.Decode(q.Object, &spec, "spec"); err != nil {
			errs = append(errs, fmt.Errorf("BackupQuota %s: %w", q.GetName(), err))
			continue
		}
		quotas = append(quotas, quota.Quota{Name: q.GetName(), Level: spec.Scope, Namespaces: spec.Namespaces, LimitBytes: spec.StoredBytes.Value(), Enforcement: spec.Enforcement})
	}
	// what the reader measured, per data set
	storage := map[string]*storageStatus{}
	var oldest time.Time // the oldest listing any size rests on
	for key, locations := range findings.DataSets {
		st := &storageStatus{}
		var measured time.Time
		for _, location := range slices.Sorted(maps.Keys(locations)) {
			for _, size := range locations[location].Sizes {
				st.Locations = append(st.Locations, storageLocation{Name: location, Repository: size.Repository, Class: ClassSealed,
					StoredBytes: size.StoredBytes, LogicalBytes: size.LogicalBytes, ProjectedBytes: size.ProjectedBytes, Measured: stamp(size.Measured)})
				st.StoredBytes = store.AddBytes(st.StoredBytes, size.StoredBytes)
				st.ProjectedBytes = store.AddBytes(st.ProjectedBytes, size.ProjectedBytes)
				st.LogicalBytes = max(st.LogicalBytes, size.LogicalBytes)
				if measured.IsZero() || size.Measured.Before(measured) {
					measured = size.Measured
				}
			}
		}
		if len(st.Locations) == 0 {
			continue
		}
		st.Measured = stamp(measured)
		if oldest.IsZero() || measured.Before(oldest) {
			oldest = measured
		}
		storage[key] = st
	}
	var usage []quota.Usage
	live := map[string]*unstructured.Unstructured{}
	for i := range sets.Items {
		ds := &sets.Items[i]
		key := ds.GetNamespace() + "/" + ds.GetName()
		live[key] = ds
		u := quota.Usage{Namespace: ds.GetNamespace(), Name: ds.GetName()}
		if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points == ClassExternal {
			// what the reader observed of the data set's source, which the reader cannot write itself
			if f, observed := findings.External[key]; observed {
				errs = append(errs, recordExternal(ctx, s.Platform, ds, observedStatus(f)))
			}
			// someone else's points count toward no quota; what the platform's repositories hold under the name does
			st := &storageStatus{}
			if location, bytes, ok := ExternalLocation(ds); ok {
				st.Locations = []storageLocation{{Name: location, Class: ClassExternal, StoredBytes: bytes}}
			}
			if held := storage[key]; held != nil {
				u.StoredBytes, u.ProjectedBytes = held.StoredBytes, held.ProjectedBytes
				st.Locations = append(st.Locations, held.Locations...)
				st.StoredBytes, st.ProjectedBytes, st.Measured = held.StoredBytes, held.ProjectedBytes, held.Measured
			} else {
				u.External = true
			}
			storage[key] = st
			usage = append(usage, u)
			continue
		}
		st := storage[key]
		if st == nil {
			st = &storageStatus{}
			storage[key] = st
		}
		u.StoredBytes, u.ProjectedBytes = st.StoredBytes, st.ProjectedBytes
		var own quotaSpec
		if raw, found, _ := unstructured.NestedMap(ds.Object, "spec", "quota"); found {
			if err := api.Decode(map[string]any{"quota": raw}, &own, "quota"); err != nil {
				errs = append(errs, fmt.Errorf("the quota of DataSet %s: %w", key, err))
			} else {
				u.Own = &quota.Quota{LimitBytes: own.StoredBytes.Value(), Enforcement: own.Enforcement}
			}
		}
		usage = append(usage, u)
	}
	// a data set whose DataSet is gone still holds its bytes until their locks end, and they count
	for key, st := range storage {
		if live[key] == nil {
			ns, name, _ := strings.Cut(key, "/")
			usage = append(usage, quota.Usage{Namespace: ns, Name: name, StoredBytes: st.StoredBytes, ProjectedBytes: st.ProjectedBytes})
		}
	}
	result := quota.Resolve(quotas, usage)

	refused := map[string]string{}
	for key, ds := range live {
		st := storage[key]
		applied, ok := result.DataSets[key]
		if ok {
			for i, scope := range applied.Scopes {
				st.Quotas = append(st.Quotas, storageQuota{Level: scope.Level, Name: scope.Quota, LimitBytes: scope.LimitBytes, UsedBytes: scope.UsedBytes,
					ProjectedBytes: scope.ProjectedBytes, Enforcement: scope.Enforcement, State: scope.State, Binding: i == applied.Binding})
			}
			if len(applied.Refusing) > 0 {
				st.CaptureRefused = refusal(applied.Refusing)
				refused[key] = st.CaptureRefused
			}
		}
		errs = append(errs, s.recordStorage(ctx, ds, *st))
	}
	byQuota := map[string][]quota.Scope{}
	for _, scope := range result.Scopes {
		if scope.Level != quota.DataSet {
			byQuota[scope.Quota] = append(byQuota[scope.Quota], scope)
		}
	}
	for i := range declared.Items {
		errs = append(errs, s.recordQuota(ctx, &declared.Items[i], byQuota[declared.Items[i].GetName()], oldest))
	}
	s.serve(result.Scopes)
	// a refusal lapses when the measurement it rests on is older than MaxAge: without sizes, backups go on
	maxAge := cmp.Or(s.MaxAge, StorageMaxAge)
	until := now.Add(maxAge)
	if !oldest.IsZero() {
		until = oldest.Add(maxAge)
	}
	s.mu.Lock()
	s.last, s.refused, s.until = now, refused, until
	s.mu.Unlock()
	if s.evaluated != nil {
		s.evaluated.Set(nil, float64(now.Unix()))
	}
	s.mu.Lock()
	s.waiting = false
	s.mu.Unlock()
	if s.pending != nil {
		s.pending.Set(nil, 0)
	}
	return errors.Join(errs...)
}

// wait records that the pass waits for the age reader's first poll, and says so once.
func (s *Storage) wait() {
	s.mu.Lock()
	first := !s.waiting
	s.waiting = true
	s.mu.Unlock()
	if s.pending != nil {
		s.pending.Set(nil, 1)
	}
	if first && s.Log != nil {
		s.Log.Info("storage quotas wait for the age reader's first poll; they are evaluated once it has polled")
	}
}

// stamp is a time as a status holds it, "" for none.
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// scopeName names a quota's scope in a sentence.
func scopeName(s quota.Scope) string {
	switch s.Level {
	case quota.Cluster:
		return fmt.Sprintf("the cluster's quota %s", s.Quota)
	case quota.Namespace:
		return fmt.Sprintf("namespace %s's quota %s", s.Namespace, s.Quota)
	}
	return "the data set's own quota"
}

// refusal says why a data set's captures are refused: each exceeded quota that refuses, with its use.
func refusal(scopes []quota.Scope) string {
	parts := make([]string, len(scopes))
	for i, s := range scopes {
		parts[i] = fmt.Sprintf("%s is exceeded (%s of %s stored) and refuses new backups", scopeName(s), api.ByteSize(s.UsedBytes), api.ByteSize(s.LimitBytes))
	}
	message := strings.Join(parts, "; ") + ". Nothing is deleted: raise the quota, or wait until stored points expire."
	if len(message) > maxRefusal {
		message = message[:maxRefusal]
	}
	return message
}

// sameMeasured reports whether a status's measured time is close enough to the new one not to be written for itself.
func sameMeasured(before, now string) bool {
	if before == now {
		return true
	}
	a, errA := time.Parse(time.RFC3339, before)
	b, errB := time.Parse(time.RFC3339, now)
	return errA == nil && errB == nil && b.Sub(a) < measuredLag && a.Sub(b) < measuredLag
}

// storageFields includes nulls for optional fields that a status merge patch must remove.
func storageFields(status any, optional ...string) (map[string]any, error) {
	fields, err := api.Encode(status)
	if err != nil {
		return nil, err
	}
	for _, key := range optional {
		if _, ok := fields[key]; !ok {
			fields[key] = nil
		}
	}
	return fields, nil
}

// recordStorage stores a DataSet's status.storage when it changed, and reports a refusal that starts or ends.
func (s *Storage) recordStorage(ctx context.Context, ds *unstructured.Unstructured, now storageStatus) error {
	var before storageStatus
	if raw, found, _ := unstructured.NestedMap(ds.Object, "status", "storage"); found {
		_ = api.Decode(map[string]any{"storage": raw}, &before, "storage")
	}
	lagging := before
	lagging.Measured = now.Measured
	for i := range lagging.Locations {
		if i < len(now.Locations) && sameMeasured(lagging.Locations[i].Measured, now.Locations[i].Measured) {
			lagging.Locations[i].Measured = now.Locations[i].Measured
		}
	}
	if sameMeasured(before.Measured, now.Measured) && reflect.DeepEqual(lagging, now) {
		return nil
	}
	// a merge patch keeps what it does not name: every field that left is named as null
	fields, err := storageFields(&now, "measured", "logicalBytes", "locations", "quotas", "captureRefused")
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"storage": fields}})
	if err != nil {
		return err
	}
	if _, err := s.Platform.Resource(BoundSets).Namespace(ds.GetNamespace()).Patch(ctx, ds.GetName(), types.MergePatchType, patch,
		metav1.PatchOptions{FieldManager: "yoink-storage"}, "status"); err != nil {
		return fmt.Errorf("the storage of DataSet %s/%s: %w", ds.GetNamespace(), ds.GetName(), err)
	}
	if s.Events == nil {
		return nil
	}
	switch {
	case now.CaptureRefused != "" && before.CaptureRefused == "":
		s.Events.Event(reference(ds), core.EventTypeWarning, "CapturesRefused", now.CaptureRefused)
	case now.CaptureRefused == "" && before.CaptureRefused != "":
		s.Events.Event(reference(ds), core.EventTypeNormal, "CapturesAllowed", "no exceeded quota refuses the data set's captures any more")
	}
	return nil
}

// recordQuota stores a BackupQuota's status when it changed, and reports its change of state.
func (s *Storage) recordQuota(ctx context.Context, q *unstructured.Unstructured, scopes []quota.Scope, measured time.Time) error {
	now := quotaStatus{ObservedGeneration: q.GetGeneration(), Measured: stamp(measured), State: quota.Ok}
	for _, scope := range scopes {
		if scope.DataSets == 0 && scope.Level == quota.Namespace {
			continue // a named namespace that holds nothing
		}
		now.Scopes = append(now.Scopes, quotaScope{Namespace: scope.Namespace, UsedBytes: scope.UsedBytes, ProjectedBytes: scope.ProjectedBytes,
			DataSets: scope.DataSets, State: scope.State, Refusing: scope.Refusing()})
		if slices.Index(quotaStates, scope.State) > slices.Index(quotaStates, now.State) {
			now.State = scope.State
		}
	}
	var before quotaStatus
	_ = api.Decode(q.Object, &before, "status")
	lagging := before
	lagging.Measured = now.Measured
	if sameMeasured(before.Measured, now.Measured) && reflect.DeepEqual(lagging, now) {
		return nil
	}
	fields, err := storageFields(&now, "measured", "scopes")
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"status": fields})
	if err != nil {
		return err
	}
	if _, err := s.Platform.Resource(Quotas).Patch(ctx, q.GetName(), types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-storage"}, "status"); err != nil {
		return fmt.Errorf("the status of BackupQuota %s: %w", q.GetName(), err)
	}
	if s.Events != nil && before.State != now.State && (before.State != "" || now.State != quota.Ok) {
		kind := core.EventTypeWarning
		if now.State == quota.Ok {
			kind = core.EventTypeNormal
		}
		s.Events.Eventf(reference(q), kind, "Quota"+now.State, "the quota's state is %s (was %s)", now.State, cmp.Or(before.State, "not evaluated"))
	}
	return nil
}

// quotaStates orders a scope's states from the best to the worst.
var quotaStates = []string{quota.Ok, quota.Warning, quota.Exceeded}

// serve replaces the quotas' series with the scopes of an evaluation.
func (s *Storage) serve(scopes []quota.Scope) {
	if s.limit == nil {
		return
	}
	limit, used, projected, refusing := map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}
	labels := map[string]map[string]string{}
	for _, scope := range scopes {
		dataSet := ""
		if scope.Level == quota.DataSet {
			dataSet = scope.Namespace + "/" + scope.DataSet
		}
		k := scope.Level + "|" + scope.Quota + "|" + scope.Namespace + "|" + dataSet
		labels[k] = map[string]string{"level": strings.ToLower(scope.Level), "quota": scope.Quota, "namespace": scope.Namespace, "dataset": dataSet}
		limit[k], used[k], projected[k] = float64(scope.LimitBytes), float64(scope.UsedBytes), float64(scope.ProjectedBytes)
		refusing[k] = 0
		if scope.Refusing() {
			refusing[k] = 1
		}
	}
	s.limit.Replace(limit, labels)
	s.used.Replace(used, labels)
	s.projected.Replace(projected, labels)
	s.refusing.Replace(refusing, labels)
}
