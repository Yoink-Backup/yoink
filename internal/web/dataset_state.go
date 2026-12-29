package web

import (
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// dataSetState is a data set's health in the console's words (Label: Protected, Backups refused, Backup failed,
// Restore test failed, Overdue, On demand, Registration problem, No backup yet, Not readable), the sentence that says why, and the run that
// decided it (RunName, "" for none). A run in progress is activity, never a state of its own.
type dataSetState struct {
	Tone, Label, Sentence, RunName string
}

// State is the data set's health in the console's words, the first that applies: a registration that is not complete,
// Backups the person may not read, a storage quota that refuses its backups, a failed backup, a failed restore test, no backup within the interval and a half, no
// complete backup yet, no schedule that backs it up, and otherwise protected.
func (r dataSetRecord) State() dataSetState {
	now := time.Now()
	h := r.Health
	if r.External {
		return externalState(r.DataSet, now)
	}
	switch {
	case r.Binding == nil:
		return dataSetState{"off", "Not registered", "No procedure binding was reported.", ""}
	case r.Binding.State != "Registered":
		return dataSetState{"warn", "Registration problem", "Its enrollment is " + r.Binding.State + ": the platform backs it up only once it is Registered.", ""}
	case h.Unreadable:
		return dataSetState{"off", "Not readable", "Your sign-in may not read this cluster's Backups, so whether its backups succeed is not known here.", ""}
	}
	if r.Storage != nil && r.Storage.CaptureRefused != "" {
		// the platform's own sentence names the quota and says that nothing is deleted
		words := r.Storage.CaptureRefused
		return dataSetState{"fail", "Backups refused", strings.ToUpper(words[:1]) + words[1:], ""}.withOverdue(r, now)
	}
	if s, failed := r.backupFailure(); failed {
		return s.withOverdue(r, now)
	}
	if s, failed := r.testFailure(); failed {
		return s
	}
	switch {
	case h.Overdue:
		return dataSetState{"warn", "Overdue", r.lastGoodWords(now) + " " + r.cadenceWords() + ".", ""}
	case h.LastGood == nil && h.Running:
		return dataSetState{"off", "No backup yet", "Its first backup runs now.", ""}
	case h.LastGood == nil && r.Schedule.OnDemand:
		return dataSetState{"off", "No backup yet", onDemandWords, ""}
	case r.Schedule.OnDemand:
		return dataSetState{"off", "On demand", onDemandWords + " " + r.lastGoodWords(now), ""}
	case h.LastGood == nil:
		return dataSetState{"off", "No backup yet", "Registered " + age(&r.Created, now) + "; its first backup starts at its tier's next slot.", ""}
	}
	sentence := r.lastGoodWords(now)
	if words := r.cadenceWords(); words != "" {
		sentence = words + "; " + strings.ToLower(sentence[:1]) + sentence[1:]
	}
	return dataSetState{"ok", "Protected", sentence, ""}
}

// onDemandWords is what the state of a data set without a schedule says.
const onDemandWords = "No schedule backs it up: a backup runs only on request."

// AttentionState leaves the age of a failed data set's last good backup to the
// overview's separate time field and overdue badge.
func (r dataSetRecord) AttentionState() dataSetState {
	if r.Health.Failed {
		r.Health.Overdue = false
	}
	return r.State()
}

// backupFailure is the state of a data set whose newest backup failed.
func (r dataSetRecord) backupFailure() (dataSetState, bool) {
	b := r.Procedure.Backup
	if b == nil || b.Phase != api.RunFailed {
		return dataSetState{}, false
	}
	return dataSetState{"fail", "Backup failed", causeOf(b.Explanation, b.Message, b.Reason).Sentence(), b.Name}, true
}

// withOverdue adds to a failure that the data set is overdue as well.
func (s dataSetState) withOverdue(r dataSetRecord, now time.Time) dataSetState {
	if r.Health.Overdue {
		s.Sentence += " " + r.lastGoodWords(now) + " " + r.cadenceWords() + "."
	}
	return s
}

// testFailure is the state of a data set whose newest restore test failed.
func (r dataSetRecord) testFailure() (dataSetState, bool) {
	d := r.Procedure.Drill
	if d == nil || d.Outcome.Status != metav1.ConditionFalse {
		return dataSetState{}, false
	}
	return dataSetState{"fail", "Restore test failed", causeOf(d.Explanation, d.Outcome.Message, d.Outcome.Reason).Sentence(), d.Name}, true
}

// lastGoodWords says how old the newest complete backup is.
func (r dataSetRecord) lastGoodWords(now time.Time) string {
	if r.Health.LastGood == nil {
		return "No backup has completed since it was registered " + age(&r.Created, now) + "."
	}
	return "Its newest complete backup is " + elapsed(r.Health.LastGood, now) + " old."
}

// cadenceWords says how often the data set is backed up, as far as the console knows: "Tier T2 backs up every hour".
func (r dataSetRecord) cadenceWords() string {
	if r.Procedure.Cadence > 0 {
		return "Tier " + strings.ToUpper(r.Tier) + " backs up " + every(r.Procedure.Cadence)
	}
	return ""
}

// KindWords is what the data set is: its subject's kind as the cluster declares it, the same for every kind, or "Data set"
// while none is known.
func (r dataSetRecord) KindWords() string {
	return firstOf(r.Binding.Subject.Kind, "Data set")
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// StatusKey is the state's key in the list's filter (?status=): fail, late, ok, or off for a data set that is not
// backed up or whose state is not known.
func (s dataSetState) StatusKey() string {
	switch s.Label {
	case "Backups refused", "Backup failed", "Restore test failed":
		return "fail"
	case "Overdue", "Listing failed", "Schedule off", "No point", "Points removed early":
		return "late"
	case "Protected":
		return "ok"
	}
	return "off"
}

// Statuses are the record's keys in the list's state filter: its state's, "late" while it is overdue, and "running" while
// a run of it runs.
func (r dataSetRecord) Statuses() string {
	keys := r.State().StatusKey()
	// a failing data set that is overdue as well counts under both, as the overview's tiles count it
	if r.Health.Overdue && keys != "late" {
		keys += " late"
	}
	if r.Health.Running {
		keys += " running"
	}
	return keys
}

// LastBackupRun is the data set's newest backup as a run, the one that runs included; nil when it has none the console
// can read.
func (r dataSetRecord) LastBackupRun() *runView {
	if b := r.Procedure.Backup; b != nil {
		return &runView{*b, r.Place}
	}
	return nil
}

// LastTestRun is the data set's newest restore test as a run.
func (r dataSetRecord) LastTestRun() *runView {
	if d := r.Procedure.Drill; d != nil {
		return &runView{d.Run(r.Cluster), r.Place}
	}
	return nil
}

// NextBackupAt is when the schedule starts the data set's next backup: as its scheduler recorded it, or counted from its
// tier's cadence; nil for a data set that is not registered, one backed up on demand only and an unknown cadence.
func (r dataSetRecord) NextBackupAt() *metav1.Time {
	// the scheduler serves a registered data set only, and none where its periodic runs are off
	if r.Binding.State != "Registered" || r.Schedule.OnDemand {
		return nil
	}
	if next := r.Schedule.NextBackup; next != nil {
		return &next.At
	}
	if r.Procedure.Cadence > 0 {
		return nextSlot(time.Now(), r.Procedure.Cadence)
	}
	return nil
}

// NewestPoint is when the data set's newest complete backup ended, and its size where the platform reports it.
func (r dataSetRecord) NewestPoint() (*metav1.Time, string) {
	if s := r.Procedure.Sealed; s != nil && s.Point != nil {
		return s.Finished, api.ByteSize(s.Point.Bytes)
	}
	return nil, ""
}

// NewestAt is when the data set's newest complete backup ended.
func (r dataSetRecord) NewestAt() *metav1.Time { at, _ := r.NewestPoint(); return at }

// NewestSize is the size of the data set's newest complete backup, "" when the platform reports none.
func (r dataSetRecord) NewestSize() string { _, size := r.NewestPoint(); return size }

// externalNote is what external points are not, which every state of such a data set says.
const externalNote = "Someone else makes them: they are not locked, and they are not a backup of the platform's."

// externalState is the state of a data set whose points someone else makes. It is never Protected: the platform only
// observes such points. It asks for a person when the listing fails, the maker's schedule is switched off, points were
// removed before they expire, there is no point, or the newest point is older than the schedule allows.
func externalState(d statusview.DataSet, now time.Time) dataSetState {
	x := d.ExternalPoints
	if x == nil {
		x = &statusview.ExternalPoints{}
	}
	interval, _ := api.ParseCadence(firstOf(x.Every, x.ExpectedEvery))
	switch {
	case x.ListError != "":
		words := "The newest listing of its points failed: " + x.ListError + "."
		if x.LastListed != nil {
			words += " What this page shows is the listing of " + age(x.LastListed, now) + "."
		}
		return dataSetState{"warn", "Listing failed", words, ""}
	case x.LastListed == nil:
		by := "its source"
		if x.Policy != "" {
			by = "policy " + x.Policy
		}
		return dataSetState{"off", "Not listed yet", "Its points have not been listed yet; " + by + " lists them. " + externalNote, ""}
	case x.ScheduleDisabled:
		return dataSetState{"warn", "Schedule off", "The schedule that makes its points is switched off at their maker's, so no new point comes. The platform reads that schedule and never sets it.", ""}
	case x.Retired && x.Newest == nil && x.Oldest == nil && x.Points == 0 && x.StoredBytes == 0 &&
		x.Every == "" && x.ExpectedEvery == "" && x.Retention == "" && len(x.OpenCopies) == 0 &&
		(x.LastRemovedEarly == nil || now.Sub(x.LastRemovedEarly.Time) >= time.Hour):
		return dataSetState{"off", "Retired", "The operator marked this resource as retired. Its latest listing has no points.", ""}
	case x.Newest == nil:
		return dataSetState{"warn", "No point", "The listing of " + age(x.LastListed, now) + " holds no point of it. " + externalNote, ""}
	case overdue(interval, x.Newest, d.Created, now):
		return dataSetState{"warn", "Overdue", "Its newest point is " + elapsed(x.Newest, now) + " old; one is made " + every(interval) + ". " + externalNote, ""}
	case x.RemovedEarly > 0 && x.LastRemovedEarly != nil && now.Sub(x.LastRemovedEarly.Time) < time.Hour:
		return dataSetState{"warn", "Points removed early", "The listing detected an early removal " + age(x.LastRemovedEarly, now) + ". " + plural(x.RemovedEarly, "point") + " removed early in total. " + externalNote, ""}
	}
	words := "Its newest point is " + elapsed(x.Newest, now) + " old"
	if x.Points > 0 {
		words = plural(x.Points, "point") + ", the newest " + elapsed(x.Newest, now) + " old"
	}
	if interval > 0 {
		words += ", made " + every(interval)
	}
	return dataSetState{"off", "Observed", words + ". " + externalNote, ""}
}

// plural is a count with its noun: "1 point", "336 points".
func plural(n int64, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.FormatInt(n, 10) + " " + noun + "s"
}

// ExternalEvery is how often the points' maker makes one, in words; "" when it does not say.
func (r dataSetRecord) ExternalEvery() string {
	if x := r.ExternalPoints; x != nil {
		if d, err := api.ParseCadence(firstOf(x.Every, x.ExpectedEvery)); err == nil && d > 0 {
			return every(d)
		}
	}
	return ""
}

// ExternalRetention is how long the points' maker keeps one, in words; "" when it does not say.
func (r dataSetRecord) ExternalRetention() string {
	if x := r.ExternalPoints; x != nil {
		if d, err := api.ParseCadence(x.Retention); err == nil && d > 0 {
			return strings.TrimPrefix(every(d), "every ")
		}
	}
	return ""
}

// ExternalSize is what the points' maker reports for them together; "" when it reports none.
func (r dataSetRecord) ExternalSize() string {
	if x := r.ExternalPoints; x != nil && x.StoredBytes > 0 {
		return api.ByteSize(x.StoredBytes)
	}
	return ""
}
