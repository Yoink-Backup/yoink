package web

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	authorizationv1 "k8s.io/api/authorization/v1"
	batch "k8s.io/api/batch/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// runHref is a run's page: /clusters/<cluster>/namespaces/<namespace>/runs/<name>, on a fleet's console and on a
// single cluster's alike.
func (p place) runHref(cluster, namespace, name string) string {
	return "/clusters/" + cluster + "/namespaces/" + namespace + "/runs/" + name
}

// runView is a run on a page, with the links of its cluster's place.
type runView struct {
	statusview.Run
	Place place
}

// Href is the run's page.
func (r runView) Href() string { return r.Place.runHref(r.Cluster, r.Namespace, r.Name) }

// DataSetHref is the run's data set's page.
func (r runView) DataSetHref() string { return r.Place.dataSetHref(r.Cluster, r.Namespace, r.DataSet) }

// PointHref is the page of the recovery point a backup sealed; "" for a run that sealed none.
func (r runView) PointHref() string {
	if r.Point == nil || r.Point.Run == "" {
		return ""
	}
	return r.DataSetHref() + "/points/" + r.Point.Run
}

// StartedAt is when the run started, or was made before it started.
func (r runView) StartedAt() *meta.Time {
	when := r.When()
	return &when
}

// KindLabel is what the run is, in plain words.
func (r runView) KindLabel() string {
	switch {
	case r.Kind == statusview.RunBackup:
		return "Backup"
	case r.Kind == statusview.RunTest:
		return "Restore test"
	case r.Mode == api.ModeBeside:
		return "Separate copy"
	}
	return "Restore"
}

// Tone is the state of the run's pill.
func (r runView) Tone() string {
	switch r.Outcome {
	case statusview.OutcomeSucceeded:
		return "ok"
	case statusview.OutcomeFailed:
		return "fail"
	case statusview.OutcomeRunning:
		return "run"
	case statusview.OutcomeStopped:
		return "off"
	case statusview.OutcomeSubjectNotReady:
		return "warn"
	}
	if r.Phase == api.RestoreVerified {
		return "warn" // a switch waits for its person
	}
	return "off"
}

// State is the word of the run's pill: its outcome, and while it runs, which step.
func (r runView) State() string {
	switch r.Outcome {
	case statusview.OutcomeSucceeded:
		if r.Kind == statusview.RunTest {
			return "Passed"
		}
		return "Succeeded"
	case statusview.OutcomeFailed:
		return "Failed"
	case statusview.OutcomeRunning:
		if r.Stop != nil {
			return "Stopping"
		}
		return "Running" + r.Progress()
	case statusview.OutcomeStopped:
		return "Stopped"
	case statusview.OutcomeSubjectNotReady:
		return "Subject not ready"
	}
	return "Waiting"
}

// Progress is " · step n of m" while the run runs, " · step n" when the platform lists a step only once it starts.
func (r runView) Progress() string {
	step := r.Running()
	if step == nil {
		return ""
	}
	// a procedure lists each step when it starts, unless it lists them ahead as pending
	listsAll := slices.ContainsFunc(r.Steps, func(s statusview.RunStep) bool { return s.State == api.RestorePending })
	if listsAll {
		return " · step " + strconv.Itoa(step.Number) + " of " + strconv.Itoa(len(r.Steps))
	}
	return " · step " + strconv.Itoa(step.Number)
}

// Why is why the run started, in a few words for the list.
func (r runView) Why() string {
	slot := ""
	if r.Trigger.Slot != nil {
		slot = ", slot " + r.Trigger.Slot.UTC().Format("2 Jan 15:04")
	}
	switch {
	case r.Trigger.By == "schedule":
		return "Schedule" + slot
	case r.Trigger.By == "rule" && r.Trigger.Rule != nil:
		return "Rule " + strconv.Itoa(r.Trigger.Rule.Rule) + " of tier " + strings.ToUpper(r.Trigger.Rule.Tier) + slot
	case r.Trigger.By == "rule":
		return "Tier restore-test rule" + slot
	case r.Trigger.By == "change":
		hex := strings.TrimPrefix(r.Trigger.Digest, "sha256:")
		return "Change test of the procedure's content digest " + hex[:min(12, len(hex))]
	}
	switch {
	case r.Trigger.Person != "" && r.Trigger.Reason != "":
		return r.Trigger.Person + ": " + r.Trigger.Reason
	case r.Trigger.Person != "":
		return r.Trigger.Person
	case r.Trigger.By == "person":
		return "A person (not recorded who)"
	}
	return "Not recorded"
}

// Took is how long the run took, or has been running.
func (r runView) Took() string {
	started := r.When()
	if r.Finished != nil {
		return duration(r.Finished.Sub(started.Time))
	}
	if r.Outcome == statusview.OutcomeRunning {
		return duration(time.Since(started.Time)) + " so far"
	}
	if r.Outcome == statusview.OutcomeWaiting && r.Started == nil {
		return "Not started"
	}
	return "Not recorded"
}

// Cause is why the run failed, in words, with the reason code they stand for.
func (r runView) Cause() cause { return causeOf(r.Explanation, r.Message, r.Reason) }

// Since is when the run started while it runs, which the page counts on from; nil once it ended.
func (r runView) Since() *meta.Time {
	if r.Finished != nil || r.Outcome != statusview.OutcomeRunning {
		return nil
	}
	started := r.When()
	return &started
}

// Suffix follows a running run's duration.
func (r runView) Suffix() string { return "so far" }

// runPage is a run's page: the run, its data set when the caller may read it, its steps grouped by phase with what the
// cluster still holds of their Jobs and Pods, how to read it from a terminal, and its object.
type runPage struct {
	Viewer viewer
	Stream string
	Run    runView
	// Set is the run's data set; nil when it is gone or the caller may not read it.
	Set     *statusview.DataSet
	Cadence time.Duration
	Phases  []phaseView
	// JobsNotice says why the steps' Jobs are not shown.
	JobsNotice string
	// Events are Kubernetes' Events on the run's object, newest first, verbatim; EventsNote says why there are none to
	// show.
	Events       []statusview.Event
	EventsNote   string
	ArchivedLogs string
	Terminal     []string
	Raw          string
	Restore      *statusview.Restore
	// Stop is the Stop action of a running run, and its form when the URL opens it (?do=stop).
	Stop      *actionButton
	StopForm  *actionForm
	UnknownDo string
	// RawLogs shows the steps' logs as the exact text they store (?logs=raw), not as records and tool output.
	RawLogs bool
}

// LogToggle is the page with its steps' logs the other way, at a step.
func (v runPage) LogToggle(step int) string {
	query := url.Values{}
	if !v.RawLogs {
		query.Set("logs", "raw")
	}
	return withQuery(v.Run.Href(), query) + "#step-" + strconv.Itoa(step)
}

// phaseView is one phase of a run's steps.
type phaseView struct {
	Name  string
	Steps []stepView
}

// stepView is one step of a run with what the cluster still holds of it: its Job (Command, identity, image, limits),
// each attempt's Pod with its exit, and the newest attempt's log.
type stepView struct {
	statusview.RunStep
	Name    string
	NotRun  bool
	JobSpec *jobFacts
	// Attempts are the step's Pods, oldest first.
	Attempts             []attemptView
	Log                  string
	LogPod, LogContainer string
	LogNote              string
	// Follow is a running step's log, which the page's stream appends to.
	Follow bool
	// Kept is a log the platform kept when the attempt ended (a StepLog of the archive API), shown once its Pod is gone;
	// Cut is how much of it the platform cut, in words, "" for none.
	Kept bool
	Cut  string
	// PodsGone is a step whose Jobs the cluster still has, but none of their Pods.
	PodsGone bool
}

// Tone is the state of the step's pill.
func (s stepView) Tone() string {
	switch {
	case s.NotRun:
		return "off"
	case s.State == api.Succeeded:
		return "ok"
	case s.State == api.Failed:
		return "fail"
	case s.State == api.Running || s.State == "Released" || s.State == "Prepared":
		return "run"
	}
	return "off"
}

// Word is the step's state in plain words.
func (s stepView) Word() string {
	switch s.Tone() {
	case "ok":
		return "Succeeded"
	case "fail":
		return "Failed"
	case "run":
		return "Running"
	}
	if s.NotRun {
		return "Not run"
	}
	return "Waiting"
}

// Open is whether the step shows its details at first: when it failed or runs.
func (s stepView) Open() bool { return s.Tone() == "fail" || s.Tone() == "run" }

// Took is how long the step took or has been running.
func (s stepView) Took() string {
	switch {
	case s.Started == nil:
		return ""
	case s.Finished != nil:
		return duration(s.Finished.Sub(s.Started.Time))
	case s.Tone() == "run":
		return duration(time.Since(s.Started.Time))
	default:
		return ""
	}
}

// Since is when the step started while it runs; nil once it ended.
func (s stepView) Since() *meta.Time {
	if s.Finished != nil || s.Tone() != "run" {
		return nil
	}
	return s.Started
}

// Suffix follows a running step's duration: none, its pill says it runs.
func (s stepView) Suffix() string { return "" }

type jobFacts struct {
	Name, UID, ServiceAccount string
	Own, Preparation          []containerFacts
}

type containerFacts struct {
	Name, Image, Limits string
	Argv                []string
	Entrypoint          bool
}

// PreparationNames are the init containers' names, for the folded preparation's summary.
func (j jobFacts) PreparationNames() string {
	var names []string
	for _, c := range j.Preparation {
		names = append(names, c.Name)
	}
	return strings.Join(names, ", ")
}

type attemptView struct {
	Pod, Node, Message string
	Started, Finished  *meta.Time
	Exit               string
	Reason             string
	Tone, Word         string
}

// Ended reports whether the attempt has a terminal outcome, even if its timestamps are incomplete.
func (a attemptView) Ended() bool { return a.Tone == "ok" || a.Tone == "fail" }

// Took is how long the attempt took or has been running.
func (a attemptView) Took() string {
	switch {
	case a.Started != nil && a.Finished != nil:
		return duration(a.Finished.Sub(a.Started.Time))
	case a.Ended():
		return "Not recorded"
	case a.Started == nil:
		return "Not started"
	}
	return duration(time.Since(a.Started.Time)) + " so far"
}

// Since is when the attempt started while it runs; nil once it ended.
func (a attemptView) Since() *meta.Time {
	if a.Finished != nil || a.Tone != "run" {
		return nil
	}
	return a.Started
}

// Suffix follows a running attempt's duration.
func (a attemptView) Suffix() string { return "so far" }

// stepName is a step's plain name: its own, or its phase and number where the platform names it only by its place.
func stepName(s statusview.RunStep) string {
	if s.Label != "" {
		return s.Label
	}
	if s.Index > 0 {
		return s.Phase + " step " + strconv.Itoa(s.Index)
	}
	return s.Phase
}

// runError answers a failed read of a run's objects: a sign-in the cluster refused as such, any other failure with the
// API server's status and its answer, which the person's own sign-in read.
func runError(w http.ResponseWriter, r *http.Request, page *template.Template, cluster string, err error) {
	var status *apierrors.StatusError
	switch {
	case apierrors.IsUnauthorized(err):
		writeError(w, http.StatusUnauthorized)
	case errors.As(err, &status) && status.ErrStatus.Code >= 400 && status.ErrStatus.Code < 600:
		failPage(w, r, page, int(status.ErrStatus.Code), "Cluster "+cluster+" refused the console's read of the run", err)
	default:
		readFailed(w, r, page, cluster, err)
	}
}

// findRun reads a run of a namespace by name: a Backup or a procedure Restore. found is false when it is neither.
func findRun(ctx context.Context, dyn dynamic.Interface, cluster, namespace, name string) (statusview.Run, bool, error) {
	denied := 0
	backup, err := dyn.Resource(api.Backups).Namespace(namespace).Get(ctx, name, meta.GetOptions{})
	switch {
	case err == nil:
		r, err := statusview.BackupRun(backup, cluster)
		return r, true, err
	case apierrors.IsForbidden(err):
		denied++
	case !apierrors.IsNotFound(err):
		return statusview.Run{}, false, err
	}
	restore, err := dyn.Resource(api.Restores).Namespace(namespace).Get(ctx, name, meta.GetOptions{})
	switch {
	case err == nil:
		r, err := statusview.RestoreRun(restore, cluster)
		if errors.Is(err, statusview.ErrNoProcedureRun) {
			return statusview.Run{}, false, nil
		}
		return r, true, err
	case apierrors.IsForbidden(err):
		denied++
	case !apierrors.IsNotFound(err):
		return statusview.Run{}, false, err
	}
	if denied > 0 {
		// a run the person may not read is no missing run
		return statusview.Run{}, false, apierrors.NewForbidden(api.Backups.GroupResource(), name, errors.New("not readable"))
	}
	return statusview.Run{}, false, nil
}

// rawObject is the run's object as YAML, without the server's field bookkeeping.
func rawObject(object map[string]any) string {
	if object == nil {
		return ""
	}
	o := unstructured.Unstructured{Object: object}
	clean := o.DeepCopy()
	clean.SetManagedFields(nil)
	out, err := yaml.Marshal(clean.Object)
	if err != nil {
		return ""
	}
	return string(out)
}

// stepJobs reads what the cluster still holds of a procedure run's steps: its Jobs (labelled with the run's UID) by
// step, oldest attempt first. A Job that runs a group of steps, each in an init container named after it, stands for
// each of them; a platform Job for the step its label names.
func stepJobs(ctx context.Context, client kubernetes.Interface, namespace, uid string) (map[string][]batch.Job, error) {
	list, err := client.BatchV1().Jobs(namespace).List(ctx, meta.ListOptions{LabelSelector: labelRun + "=" + uid})
	if err != nil {
		return nil, err
	}
	byStep := map[string][]batch.Job{}
	for _, j := range list.Items {
		if owner := meta.GetControllerOf(&j); owner == nil || string(owner.UID) != uid {
			continue
		}
		var steps []string
		for _, c := range j.Spec.Template.Spec.InitContainers {
			if procedureStep(c) {
				steps = append(steps, c.Name)
			}
		}
		if len(steps) == 0 {
			steps = []string{j.Labels[api.Key("step")]}
		}
		for _, step := range steps {
			byStep[step] = append(byStep[step], j)
		}
	}
	for _, jobs := range byStep {
		slices.SortFunc(jobs, func(a, b batch.Job) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	}
	return byStep, nil
}

func procedureStep(c core.Container) bool {
	return len(c.Args) > 0 && c.Args[0] == "procedure-step"
}

// stepContainers splits preparation from the containers running this step. In a grouped Job
// each step is an init container, and later containers have no part in this step.
func stepContainers(p core.PodSpec, key string) (preparation, own []core.Container) {
	for i, c := range p.InitContainers {
		if c.Name == key && procedureStep(c) {
			return p.InitContainers[:i], p.InitContainers[i : i+1]
		}
	}
	return p.InitContainers, p.Containers
}

// labelRun is the label the coordinator puts on every Job of a run: the run's UID.
var labelRun = api.Key("run")

// describeJob is what a step's Job ran: each container's image, command and limits, never its environment.
func describeJob(j *batch.Job, key string) *jobFacts {
	prep, own := stepContainers(j.Spec.Template.Spec, key)
	return &jobFacts{Name: j.Name, UID: string(j.UID), ServiceAccount: j.Spec.Template.Spec.ServiceAccountName,
		Preparation: describeContainers(prep), Own: describeContainers(own)}
}

func describeContainers(containers []core.Container) []containerFacts {
	var facts []containerFacts
	for _, c := range containers {
		var limits []string
		for _, name := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
			if q, ok := c.Resources.Limits[name]; ok {
				limits = append(limits, string(name)+" "+q.String())
			}
		}
		facts = append(facts, containerFacts{Name: c.Name, Image: c.Image, Limits: strings.Join(limits, ", "),
			Argv: append(slices.Clone(c.Command), c.Args...), Entrypoint: len(c.Command) == 0})
	}
	return facts
}

// jobPods lists the attempts of each Job once during a single run-page request.
type jobPods struct {
	client coreclient.PodInterface
	listed map[types.UID][]core.Pod
}

func (r jobPods) owned(ctx context.Context, uid types.UID) ([]core.Pod, error) {
	if pods, ok := r.listed[uid]; ok {
		return pods, nil
	}
	list, err := r.client.List(ctx, meta.ListOptions{LabelSelector: "batch.kubernetes.io/controller-uid=" + string(uid)})
	if err != nil {
		return nil, err
	}
	pods := slices.DeleteFunc(list.Items, func(p core.Pod) bool {
		owner := meta.GetControllerOf(&p)
		return owner == nil || owner.UID != uid
	})
	slices.SortFunc(pods, func(a, b core.Pod) int { return a.CreationTimestamp.Compare(b.CreationTimestamp.Time) })
	r.listed[uid] = pods
	return pods, nil
}

// attempts reads a step's Pods, the attempts of its Jobs, with each one's exit, and the newest attempt's log.
func (s *stepView) attempts(ctx context.Context, reader jobPods, jobs []batch.Job) {
	// A recorded attempt carries the coordinator's details, even after its Pod is gone.
	recorded := make(map[string]bool, len(s.Attempts))
	for _, a := range s.Attempts {
		recorded[a.Pod] = true
	}
	var listErr error
	var newest *core.Pod
	var container string
	for _, j := range jobs {
		pods, err := reader.owned(ctx, j.UID)
		if err != nil {
			listErr = err
			break
		}
		for i := range pods {
			p := &pods[i]
			_, own := stepContainers(p.Spec, s.Key)
			container = own[0].Name
			if !recorded[p.Name] {
				s.Attempts = append(s.Attempts, attemptOf(p, container))
			}
			newest = p
		}
	}
	if len(recorded) > 0 && len(s.Attempts) > len(recorded) {
		// Interleave both histories by start time, with pending attempts last.
		sort.SliceStable(s.Attempts, func(i, j int) bool {
			a, b := s.Attempts[i].Started, s.Attempts[j].Started
			return a != nil && (b == nil || a.Before(b))
		})
	}
	if listErr != nil {
		s.LogNote = "You may not list this step's Pods, so its log is not shown."
		return
	}
	if newest == nil {
		s.LogNote = "The Pods of this step are gone, so its log is no longer in the cluster."
		s.PodsGone = true
		return
	}
	lines := int64(300)
	stream, err := reader.client.GetLogs(newest.Name, &core.PodLogOptions{Container: container, Timestamps: true, TailLines: &lines}).Stream(ctx)
	if err != nil {
		s.LogNote = "The log of this step's newest attempt could not be read."
		if apierrors.IsForbidden(err) {
			s.LogNote = "You may not read Pod logs in this namespace."
		}
		return
	}
	defer stream.Close()
	tail, err := logTail(stream)
	if err != nil {
		s.LogNote = "The log of this step's newest attempt could not be read completely."
		return
	}
	s.Log = tail
	s.LogPod, s.LogContainer = newest.Name, container
}

// logTail shows the newest whole log lines in 64 KiB. If the last line alone exceeds
// that window, it keeps its timestamp for live following and marks the omitted text.
func logTail(stream io.Reader) (string, error) {
	const most = 64 << 10
	const inputLimit = 16 << 20
	input := &io.LimitedReader{R: stream, N: inputLimit + 1}
	reader := bufio.NewReader(input)
	var raw, lastPrefix []byte
	lineStart := true
	for {
		part, err := reader.ReadSlice('\n')
		if input.N == 0 {
			return "", fmt.Errorf("the Pod log is larger than %d bytes", inputLimit)
		}
		if lineStart && len(part) > 0 {
			lastPrefix = append(lastPrefix[:0], part[:min(len(part), len(time.RFC3339Nano)+1)]...)
		}
		// Compact in batches. The extra byte tells whether the window starts at a line boundary.
		if len(raw)+len(part) > 2*most {
			raw = append(raw[:0], raw[len(raw)-most-1:]...)
		}
		raw = append(raw, part...)
		lineStart = err == nil
		if err == io.EOF {
			break
		}
		if err != nil && err != bufio.ErrBufferFull {
			return "", err
		}
	}
	offset := max(0, len(raw)-most)
	text := strings.ToValidUTF8(string(raw[offset:]), "\uFFFD")
	start := max(0, len(text)-most)
	if start == 0 && (offset == 0 || raw[offset-1] == '\n') || start > 0 && text[start-1] == '\n' {
		return text[start:], nil
	}
	if i := strings.IndexByte(text[start:], '\n'); i >= 0 && start+i+1 < len(text) {
		return text[start+i+1:], nil
	}

	// The final line alone exceeds the window. Keep its timestamp when supplied by Kubernetes.
	prefix := "[…] "
	if stamp, _, found := bytes.Cut(lastPrefix, []byte(" ")); found {
		if _, err := time.Parse(time.RFC3339Nano, string(stamp)); err == nil {
			prefix = string(stamp) + " " + prefix
		}
	}
	start = max(start, len(text)+len(prefix)-most)
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return prefix + text[start:], nil
}

// recordedAttempt is one attempt of a step as the platform recorded it: its Pod, node, times and how it ended.
func recordedAttempt(a api.Attempt) attemptView {
	v := attemptView{Pod: a.Pod, Node: a.Node, Started: a.StartedAt, Finished: a.FinishedAt, Reason: a.Reason, Message: a.Message, Tone: "run", Word: "Running"}
	if a.ExitCode != nil {
		v.Exit = strconv.Itoa(int(*a.ExitCode))
		if a.Signal != 0 {
			v.Exit += " (signal " + strconv.Itoa(int(a.Signal)) + ")"
		}
		if a.Container != "" {
			v.Exit += " from " + a.Container
		}
	}
	switch {
	case a.ExitCode != nil && *a.ExitCode == 0:
		v.Tone, v.Word = "ok", "Succeeded"
	case a.ExitCode != nil, a.FinishedAt != nil:
		v.Tone, v.Word = "fail", "Failed"
	case a.StartedAt == nil:
		v.Tone, v.Word = "off", "Waiting"
	}
	return v
}

// attemptOf shows the live Pod's outcome for the named step container.
func attemptOf(p *core.Pod, container string) attemptView {
	attempt := api.Attempt{Pod: p.Name, Node: p.Spec.NodeName, StartedAt: p.Status.StartTime}
	a := recordedAttempt(attempt)
	a.Tone, a.Word = "off", "Waiting"
	for _, statuses := range [][]core.ContainerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		i := slices.IndexFunc(statuses, func(c core.ContainerStatus) bool { return c.Name == container })
		if i < 0 {
			continue
		}
		state := statuses[i].State
		switch {
		case state.Terminated != nil:
			t := state.Terminated
			attempt.Container, attempt.ExitCode, attempt.Signal, attempt.Reason = container, &t.ExitCode, t.Signal, t.Reason
			if !t.StartedAt.IsZero() {
				attempt.StartedAt = &t.StartedAt
			}
			if !t.FinishedAt.IsZero() {
				attempt.FinishedAt = &t.FinishedAt
			}
			return recordedAttempt(attempt)
		case state.Running != nil:
			a.Tone, a.Word = "run", "Running"
			if !state.Running.StartedAt.IsZero() {
				a.Started = &state.Running.StartedAt
			}
		case state.Waiting != nil:
			a.Reason, a.Message = state.Waiting.Reason, state.Waiting.Message
		}
		break
	}
	if a.Exit == "" && p.Status.Phase == core.PodFailed {
		a.Tone, a.Word = "fail", "Failed"
	}
	return a
}

// showRun serves a run's page: /namespaces/<namespace>/runs/<name> below its cluster.
func showRun(page *template.Template, client func(string) (kubernetes.Interface, dynamic.Interface, error), here place, logExplore *LogExplore,
	who func(context.Context, string) viewer, jobs Jobs) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		namespace, name := r.PathValue("namespace"), r.PathValue("name")
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || !statusview.ValidNamespace(namespace) || len(validation.IsDNS1123Subdomain(name)) != 0 || !onlyOnce(query, "do", "logs") ||
			(query.Has("logs") && query.Get("logs") != "raw") {
			writeError(w, http.StatusBadRequest)
			return
		}
		core, dyn, err := client(token)
		if err != nil {
			clientFailed(w, r, page, here.Cluster, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		viewerRead := make(chan viewer, 1)
		go func() { viewerRead <- who(ctx, token) }()
		run, found, err := findRun(ctx, dyn, here.Cluster, namespace, name)
		if err != nil && !apierrors.IsForbidden(err) {
			runError(w, r, page, here.Cluster, err)
			return
		}
		v := runPage{Run: runView{run, here}, Stream: here.streamHref(here.Cluster, namespace), RawLogs: query.Has("logs")}
		v.Run.Cluster, v.Run.Namespace, v.Run.Name = here.Cluster, namespace, name
		code := http.StatusOK
		switch {
		case apierrors.IsForbidden(err):
			code = http.StatusForbidden
		case !found:
			code = http.StatusNotFound
		default:
			v.complete(ctx, core, dyn, logExplore)
			v.stop(ctx, core, jobs, here, query.Get("do"))
		}
		v.Viewer = <-viewerRead
		template := map[int]string{http.StatusOK: "run", http.StatusForbidden: "run-denied", http.StatusNotFound: "run-missing"}[code]
		servePage(w, r, page, template, v, code)
	}
}

// complete reads what the page shows besides the run: its data set and tier cadence, and its steps' Jobs and Pods.
func (v *runPage) complete(ctx context.Context, client kubernetes.Interface, dyn dynamic.Interface, logExplore *LogExplore) {
	run := v.Run.Run
	if o, err := dyn.Resource(api.DataSets).Namespace(run.Namespace).Get(ctx, run.DataSet, meta.GetOptions{}); err == nil {
		if set, ok, err := statusview.DataSetView(o); err == nil && ok {
			v.Set = &set
			if set.Tier != "" {
				if tier, err := statusview.ReadTier(ctx, dyn, set.Tier); err == nil {
					v.Cadence = tier.CaptureEvery
				}
			}
		}
	}
	jobs := map[string][]batch.Job{}
	switch {
	case run.Engine == statusview.EngineProcedure && run.UID != "":
		var err error
		if jobs, err = stepJobs(ctx, client, run.Namespace, run.UID); err != nil {
			v.JobsNotice = "You may not list Jobs in this namespace, so the steps' commands, attempts and logs are not shown."
			if !apierrors.IsForbidden(err) {
				v.JobsNotice = "The steps' Jobs could not be read, so their commands, attempts and logs are not shown."
			}
		}
	}
	failed := false
	reader := jobPods{client: client.CoreV1().Pods(run.Namespace), listed: make(map[types.UID][]core.Pod)}
	for _, s := range run.Steps {
		step := stepView{RunStep: s, Name: stepName(s)}
		for _, a := range s.Attempts {
			step.Attempts = append(step.Attempts, recordedAttempt(a))
		}
		step.NotRun = failed && (s.State == "" || s.State == api.RestorePending)
		failed = failed || s.State == api.Failed
		if found := jobs[s.Key]; len(found) > 0 {
			step.JobSpec = describeJob(&found[len(found)-1], s.Key)
			step.attempts(ctx, reader, found)
		}
		// Attempt timestamps survive Job cleanup. Fill only the step times the coordinator omitted.
		if n := len(step.Attempts); n > 0 {
			if step.Started == nil {
				step.Started = step.Attempts[0].Started
			}
			if step.Finished == nil && (step.State == api.Succeeded || step.State == api.Failed) {
				step.Finished = step.Attempts[n-1].Finished
			}
		}
		if len(v.Phases) == 0 || v.Phases[len(v.Phases)-1].Name != s.Phase {
			v.Phases = append(v.Phases, phaseView{Name: s.Phase})
		}
		v.Phases[len(v.Phases)-1].Steps = append(v.Phases[len(v.Phases)-1].Steps, step)
	}
	logs := v.keptLogs(ctx, dyn)
	if v.readEvents(ctx, client, dyn) {
		v.Stream += "&" + url.Values{"events": {run.Resource + "/" + run.Name}}.Encode()
	}
	// the page's stream follows the log of the step that runs
	for i := range v.Phases {
		for j := range v.Phases[i].Steps {
			if s := &v.Phases[i].Steps[j]; s.Tone() == "run" && s.LogPod != "" {
				s.Follow = true
				query := url.Values{"log": {s.LogPod + "/" + s.LogContainer}}
				if last := strings.LastIndex(strings.TrimRight(s.Log, "\n"), "\n"); s.Log != "" {
					stamp, _, _ := strings.Cut(strings.TrimRight(s.Log, "\n")[last+1:], " ")
					query.Set("after", stamp)
				}
				v.Stream += "&" + query.Encode()
			}
		}
	}
	v.ArchivedLogs = logExplore.link(v, logs)
	v.Raw = rawObject(run.Object)
	resource := strings.ToLower(run.Resource)
	v.Terminal = []string{
		v.Run.Place.kubectl(run.Namespace) + " get " + resource + " " + run.Name + " -o yaml",
		v.Run.Place.kubectl(run.Namespace) + " get events --field-selector involvedObject.name=" + run.Name,
	}
	if run.UID != "" {
		v.Terminal = append(v.Terminal, v.Run.Place.kubectl(run.Namespace)+" get jobs -l "+labelRun+"="+run.UID)
	}
	for _, phase := range v.Phases {
		for _, s := range phase.Steps {
			if s.JobSpec != nil && s.Open() {
				v.Terminal = append(v.Terminal, v.Run.Place.kubectl(run.Namespace)+" logs job/"+s.JobSpec.Name)
			}
		}
	}
	v.Terminal = append(v.Terminal, "yoink status --cluster "+run.Cluster+" --namespace "+run.Namespace)
	if run.Resource == "Restore" && run.Object != nil {
		o := unstructured.Unstructured{Object: run.Object}
		restore, ok, err := statusview.RestoreOf(&o, run.Cluster)
		if err == nil && ok {
			v.Restore = &restore
		}
	}
}

// stop offers a running run's Stop and opens its form when the URL names it; any other action it names is shown as such.
func (v *runPage) stop(ctx context.Context, client kubernetes.Interface, jobs Jobs, here place, do string) {
	page := v.Run.Href()
	var right actionRight
	if v.Run.Outcome == statusview.OutcomeRunning {
		resource := strings.ToLower(v.Run.Resource) + "s"
		switch {
		case !jobs.Enabled || jobs.Origin == "":
			right = actionRight{Blocked: "This console starts and stops no runs: it is set up to read only."}
		default:
			// a stop is a patch of the run's spec, which admission lets a person make once
			right = actionRight{Needs: "patch " + resource + " in namespace " + v.Run.Namespace, Holder: jobs.Holders["patch "+resource+"."+api.Group],
				Allowed: mayAccess(ctx, client, authorizationv1.ResourceAttributes{Namespace: v.Run.Namespace, Verb: "patch", Group: api.Group, Resource: resource, Name: v.Run.Name})}
			// whoever may restore a data set may stop its restore: admission asks for the store's update as well, but not
			// for a restore test
			if v.Run.Resource == "Restore" && v.Run.Kind != statusview.RunTest && v.Set != nil {
				update, _ := storeRights(ctx, client, jobs.Holders, *v.Set)
				right = allOf(right, update)
			}
		}
		form := runStop(*v, right, here.Prefix(), page)
		v.Stop = &actionButton{Label: "Stop", Href: page + "?do=" + doStop, May: !form.Disabled()}
		if do == doStop {
			v.StopForm = form
			return
		}
	}
	if do != "" {
		v.UnknownDo = do
	}
}

// keptLogs shows the log the platform kept of each step whose Pods are gone: the newest attempt's StepLog, read through
// the archive API with the person's token. It returns the listed log metadata for the run's Grafana link.
func (v *runPage) keptLogs(ctx context.Context, dyn dynamic.Interface) []archive.StepLog {
	run := v.Run.Run
	if run.Engine != statusview.EngineProcedure || run.UID == "" || (run.Resource != "Backup" && run.Resource != "Restore") {
		return nil
	}
	logs, err := statusview.ReadStepLogs(ctx, dyn, run.Namespace, run.UID)
	note := ""
	switch {
	case apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err):
		note = "Kept logs need the right to read pod logs in " + run.Namespace + "."
	case err != nil:
		note = "The archive of step logs does not answer, so this step's kept log is not shown."
	}
	// the newest attempt's StepLog of each step: ReadStepLogs lists them oldest first
	newest := map[string]string{}
	for _, l := range logs {
		newest[l.Spec.Step] = l.Name
	}
	for i := range v.Phases {
		for j := range v.Phases[i].Steps {
			s := &v.Phases[i].Steps[j]
			// only an attempt that ended and whose Pods are gone: a running step's log is its live Pod's, and a log the
			// console could not read from a Pod that is there is no case for an older attempt's kept one
			gone := s.PodsGone || s.JobSpec == nil
			if s.Log != "" || !gone || s.Tone() == "run" || s.NotRun || s.State == "" || s.State == api.RestorePending {
				continue
			}
			if note != "" {
				s.LogNote = note
				continue
			}
			name, ok := newest[s.Key]
			if !ok {
				continue
			}
			kept, err := statusview.ReadStepLog(ctx, dyn, run.Namespace, name)
			if err != nil {
				s.LogNote = "The kept log of this step could not be read."
				continue
			}
			s.Log, s.LogPod, s.LogContainer, s.Kept, s.LogNote = kept.Log, kept.Spec.Pod, kept.Spec.Container, true, ""
			if kept.Log == "" {
				s.LogNote = "The platform kept this step's log; its container wrote nothing to it."
			}
			if kept.Spec.Original > kept.Spec.Bytes {
				s.Cut = api.ByteSize(kept.Spec.Bytes) + " of its " + api.ByteSize(kept.Spec.Original)
			}
		}
	}
	return logs
}

// NextSlot is when the run's data set is due next, after now: as the scheduler records it on the data set, or the next
// slot of its tier's cadence; nil while no schedule backs the data set up. A run's own slot plus the cadence would be long past for an older run.
func (v runPage) NextSlot() *meta.Time {
	if v.Set != nil && v.Set.Schedule.NextBackup != nil && v.Set.Schedule.NextBackup.At.After(time.Now()) {
		return &v.Set.Schedule.NextBackup.At
	}
	if v.Cadence <= 0 || v.Run.Trigger.Slot == nil || (v.Set != nil && v.Set.Schedule.OnDemand) {
		return nil
	}
	return nextSlot(time.Now(), v.Cadence)
}

// Title is the page's title: the run's state, so that a background tab tells its outcome, then its kind and name.
func (v runPage) Title() string { return v.Run.State() + " · Run " + v.Run.Name + " · Yoink!" }

// runDetailRedirect sends a run's page as earlier versions linked it (/runs/detail?namespace=…&backup=… or &job=…) to
// the run's page.
func runDetailRedirect(here place) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		namespace, name := q.Get("namespace"), cmp.Or(q.Get("backup"), q.Get("job"))
		if !statusview.ValidNamespace(namespace) || len(validation.IsDNS1123Subdomain(name)) != 0 {
			writeError(w, http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, here.runHref(here.Cluster, namespace, name), http.StatusMovedPermanently)
	}
}

// restoresRedirect sends the Restores list of earlier versions to the Runs, which list every restore and restore test;
// a link to one restore (its fragment) opens that run's page (navigation.js), which needs its cluster: a single
// cluster's console names its own.
func restoresRedirect(cluster string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if cluster != "" && query.Get("cluster") == "" {
			query.Set("cluster", cluster)
		}
		http.Redirect(w, r, withQuery("/runs", query), http.StatusMovedPermanently)
	}
}

// readEvents reads the Events on the run's object, newest first.
func (v *runPage) readEvents(ctx context.Context, client kubernetes.Interface, dyn dynamic.Interface) bool {
	run := v.Run.Run
	if run.Resource == "" || run.Name == "" {
		return false
	}
	// Events are any app's in the namespace: the console shows them only to who may list them there anyway
	if !mayListEvents(ctx, client, run.Namespace) {
		v.EventsNote = "Events need the right to list Events in " + run.Namespace + "; the steps above carry the same facts from the run's status."
		return false
	}
	found, err := statusview.ReadEvents(ctx, dyn, run.Namespace, runEventsSelector(run.Resource, run.Name))
	switch {
	case err != nil:
		v.EventsNote = "The cluster's Events could not be read."
	case len(found) == 0:
		v.EventsNote = "No Events are on this run: the cluster keeps Events for an hour."
	}
	v.Events = found
	return err == nil
}

// mayListEvents is whether the person may list Events in a namespace, or in every one.
func mayListEvents(ctx context.Context, client kubernetes.Interface, namespace string) bool {
	return mayAccess(ctx, client, authorizationv1.ResourceAttributes{Namespace: namespace, Verb: "list", Resource: "events"})
}
