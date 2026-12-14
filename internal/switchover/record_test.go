package switchover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// records is a RecordWriter that keeps every copy of the record it was given, by the cluster its keys reach: the
// target (https://target.example.com) or the source (https://source.example.com).
type records struct {
	mu      sync.Mutex
	written map[string][]*v1alpha2.Switchover
	// fail refuses every write with this error
	fail error
}

func (r *records) Write(_ context.Context, keys map[string]string, s *v1alpha2.Switchover) error {
	if r.fail != nil {
		return r.fail
	}
	where := map[string]string{"https://target.example.com": RecordsTarget, "https://source.example.com": RecordsSource}[keys["server"]]
	if where == "" {
		return errors.New("the record goes to another cluster")
	}
	if s.Spec.RecordedIn != where {
		return errors.New("the copy for the " + s.Spec.RecordedIn + " reached the " + where)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.written == nil {
		r.written = map[string][]*v1alpha2.Switchover{}
	}
	r.written[where] = append(r.written[where], s)
	return nil
}

// copies are the records written into a place so far.
func (r *records) copies(where string) []*v1alpha2.Switchover {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*v1alpha2.Switchover(nil), r.written[where]...)
}

// last is the latest record written into a place.
func (r *records) last(t *testing.T, where string) *v1alpha2.Switchover {
	t.Helper()
	written := r.copies(where)
	if len(written) == 0 {
		t.Fatalf("no record in the %s", where)
	}
	return written[len(written)-1]
}

// awaitRecord waits until a record written into a place meets want.
func (r *records) awaitRecord(t *testing.T, where string, want func(*v1alpha2.Switchover) bool) *v1alpha2.Switchover {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for _, s := range r.copies(where) {
			if want(s) {
				return s
			}
		}
	}
	t.Fatalf("no such record in the %s: %d written", where, len(r.copies(where)))
	return nil
}

func keysOf(t *testing.T, server string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "server"), []byte(server), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// sourcePlan is enginePlan with the source's API binding and where the plan's records go ("" for the default).
func sourcePlan(records string) string {
	plan := strings.Replace(enginePlan, "source: {cluster: a}", "source: {cluster: a, apiBinding: sourceApi}", 1)
	plan = strings.Replace(plan, "  bindings:\n    - {name: targetApi", "  bindings:\n    - {name: sourceApi, formatRef: kubernetes-api}\n    - {name: targetApi", 1)
	if records != "" {
		plan = strings.Replace(plan, "  mode: fresh\n", "  mode: fresh\n  records: "+records+"\n", 1)
	}
	return plan
}

func step(r *v1alpha2.Switchover, phase, name string) *v1alpha2.SwitchoverStepRecord {
	for i := range r.Spec.Phases {
		for j := range r.Spec.Phases[i].Steps {
			if r.Spec.Phases[i].Name == phase && r.Spec.Phases[i].Steps[j].Name == name {
				return &r.Spec.Phases[i].Steps[j]
			}
		}
	}
	return nil
}

// A run writes its record while it runs, not only when it ends: the step that runs, with its start and the time it
// may take, its phase, and the outcome Running, so a console shows where the run stands.
func TestARunWritesItsRecordWhileItRuns(t *testing.T) {
	b, f, p, dir := engineBundle(t, sourcePlan("")), &fakeEngine{}, &person{}, t.TempDir()
	rec := &records{}
	var running *v1alpha2.Switchover
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Records = rec
		o.Bind = map[string]string{"sourceApi": keysOf(t, "https://source.example.com")}
		o.Hook = func(at string) error {
			if at == "started:precheck.third" {
				running = rec.awaitRecord(t, RecordsSource, func(s *v1alpha2.Switchover) bool {
					third := step(s, "precheck", "third")
					return third != nil && third.State == Running
				})
			}
			return nil
		}
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Close(5 * time.Second)
	if running.Spec.Outcome != Running || running.Spec.Phase != "precheck" || running.Spec.Step != "precheck.third" || running.Spec.Ended != nil {
		t.Fatalf("the record while precheck.third ran: %+v", running.Spec)
	}
	third := step(running, "precheck", "third")
	if third.Started == nil || third.Ended != nil || third.Timeout == nil || third.Timeout.Duration != time.Hour || third.Attempts != 1 {
		t.Fatalf("the running step: %+v", third)
	}
	if running.Spec.Updated == nil || running.Spec.RecordedIn != RecordsSource {
		t.Fatalf("the copy says neither when nor where it was written: %+v", running.Spec)
	}
	if first := step(running, "provision", "first"); first.State != Succeeded || first.Started == nil || first.Ended == nil {
		t.Fatalf("a step that ran: %+v", first)
	}
	last := rec.last(t, RecordsSource)
	if last.Spec.Outcome != Succeeded || last.Spec.Ended == nil || last.Spec.Step != "verify.fourth" {
		t.Fatalf("the last record: %+v", last.Spec)
	}
}

// A failed step is in the record as soon as it failed, with its reason, before anyone ends the run.
func TestTheRecordNamesAFailedStepWithItsReason(t *testing.T) {
	b, p, dir := engineBundle(t, sourcePlan("")), &person{}, t.TempDir()
	f := &fakeEngine{failAct: "third"}
	rec := &records{}
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Records = rec
		o.Bind = map[string]string{"sourceApi": keysOf(t, "https://source.example.com")}
	})
	if err := e.Run(context.Background()); err == nil {
		t.Fatal("the run of a failing step succeeded")
	}
	e.Close(5 * time.Second)
	last := rec.last(t, RecordsSource)
	third := step(last, "precheck", "third")
	if last.Spec.Outcome != Failed || last.Spec.Step != "precheck.third" || third.State != Failed || !strings.Contains(third.Error, "exited with code 1") || third.Ended == nil {
		t.Fatalf("the record of the failed run: %+v, its step %+v", last.Spec, third)
	}
}

// The record goes where the plan's records says: both clusters by default, each copy saying where it lies, or only
// the target or only the source. The target gets its copy once the step that provides its binding succeeded.
func TestTheRecordGoesWhereThePlanSays(t *testing.T) {
	for _, c := range []struct {
		records        string
		target, source bool
	}{{"", true, true}, {"both", true, true}, {"target", true, false}, {"source", false, true}} {
		t.Run("records="+c.records, func(t *testing.T) {
			b, f, p, dir := engineBundle(t, sourcePlan(c.records)), &fakeEngine{}, &person{}, t.TempDir()
			rec := &records{}
			e := open(t, b, dir, f, p, func(o *Options) {
				o.Records = rec
				o.Bind = map[string]string{"sourceApi": keysOf(t, "https://source.example.com")}
			})
			if err := e.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			e.Close(5 * time.Second)
			for where, want := range map[string]bool{RecordsTarget: c.target, RecordsSource: c.source} {
				written := rec.copies(where)
				if want != (len(written) > 0) {
					t.Fatalf("the %s holds %d records", where, len(written))
				}
				if want && (written[len(written)-1].Spec.Outcome != Succeeded || written[len(written)-1].Spec.RecordedIn != where) {
					t.Fatalf("the %s's last record: %+v", where, written[len(written)-1].Spec)
				}
			}
			if c.target {
				// the target's binding comes from provision.kubeconfig's output
				if first := rec.copies(RecordsTarget)[0]; step(first, "provision", "kubeconfig").State != Succeeded {
					t.Fatalf("the target's first record: %+v", first.Spec)
				}
			}
		})
	}
}

// A record that cannot be written never fails the run: the run goes on and ends as it would, and the reason is said
// once, not at every write.
func TestAFailedRecordWriteNeverFailsTheRun(t *testing.T) {
	b, f, p, dir := engineBundle(t, sourcePlan("")), &fakeEngine{}, &person{}, t.TempDir()
	rec := &records{fail: errors.New("switchovers.backup.yoink-backup.org is forbidden")}
	var said bytes.Buffer
	var mu sync.Mutex
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Records = rec
		o.Err = writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return said.Write(p) })
		o.Bind = map[string]string{"sourceApi": keysOf(t, "https://source.example.com")}
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatalf("the run: %v", err)
	}
	e.Close(5 * time.Second)
	if j, _ := ReadJournal(dir); j.Outcome != Succeeded {
		t.Fatalf("the run: %s", j.Outcome)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, where := range []string{"source", "target"} {
		if n := strings.Count(said.String(), "the "+where+" gets no Switchover record now: switchovers.backup.yoink-backup.org is forbidden"); n != 1 {
			t.Fatalf("the %s's failure said %d times: %s", where, n, said.String())
		}
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

// No copy of the record holds an output marked secret: neither by its name nor its value.
func TestNoRecordHoldsASecret(t *testing.T) {
	b, f, p, dir := engineBundle(t, sourcePlan("")), &fakeEngine{}, &person{}, t.TempDir()
	rec := &records{}
	e := open(t, b, dir, f, p, func(o *Options) {
		o.Records = rec
		o.Bind = map[string]string{"sourceApi": keysOf(t, "https://source.example.com")}
	})
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Close(5 * time.Second)
	written := append(rec.copies(RecordsSource), rec.copies(RecordsTarget)...)
	if len(written) < 2 {
		t.Fatalf("%d records", len(written))
	}
	for _, r := range written {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "secret-token") {
			t.Fatalf("a record holds the secret output's value: %s", raw)
		}
		if kubeconfig := step(r, "provision", "kubeconfig"); kubeconfig != nil {
			if _, kept := kubeconfig.Outputs["api"]; kept {
				t.Fatal("a record holds the secret output")
			}
		}
	}
}

// blockingRecords hands each record it is given to the test, which takes it from the channel.
type blockingRecords chan *v1alpha2.Switchover

func (b blockingRecords) Write(ctx context.Context, _ map[string]string, s *v1alpha2.Switchover) error {
	select {
	case b <- s:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Between changes of a state, the record goes out at most once per interval; a change of a state goes out at once, and
// the end of a command always.
func TestTheRecordIsThrottledBetweenChangesOfAState(t *testing.T) {
	clock := time.Date(2027, 1, 14, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); clock = clock.Add(d) }
	out := make(blockingRecords)
	l := newLiveRecords(out, io.Discard, now, time.Minute)
	defer l.close(time.Second)
	copies := func() []recordCopy { return []recordCopy{{recordPlace{RecordsSource, "api"}, nil}} }
	record := func(state string) *v1alpha2.Switchover {
		return &v1alpha2.Switchover{Spec: v1alpha2.SwitchoverSpec{Outcome: Running, Phases: []v1alpha2.SwitchoverPhaseRecord{
			{Name: "restore", State: Running, Steps: []v1alpha2.SwitchoverStepRecord{{Name: "copy", State: state}}}}}}
	}
	got := func(what string) *v1alpha2.Switchover {
		t.Helper()
		select {
		case r := <-out:
			return r
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no record", what)
		}
		return nil
	}
	none := func(what string) {
		t.Helper()
		select {
		case r := <-out:
			t.Fatalf("%s: a record went out: %+v", what, r.Spec)
		case <-time.After(100 * time.Millisecond):
		}
	}
	l.note(record(Running), copies, false)
	if r := got("the first"); !r.Spec.Updated.Time.Equal(clock) {
		t.Fatalf("the first record's time %v", r.Spec.Updated)
	}
	advance(10 * time.Second)
	l.note(record(Running), copies, false)
	none("no change within the interval")
	l.note(record(Succeeded), copies, false)
	if r := got("a change of a state"); r.Spec.Phases[0].Steps[0].State != Succeeded {
		t.Fatalf("the change: %+v", r.Spec)
	}
	l.note(record(Succeeded), copies, true)
	got("the end of a command")
	advance(time.Minute)
	l.note(record(Succeeded), copies, false)
	got("no change for the interval")
}

// While a command goes on and nothing changes, the run writes its record again once per interval, so its time tells a
// run that goes on from one that ended without a word.
func TestTheRecordIsWrittenAgainWhileNothingChanges(t *testing.T) {
	clock := time.Date(2027, 1, 14, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	out := make(blockingRecords)
	l := newLiveRecords(out, io.Discard, now, 20*time.Millisecond)
	defer l.close(time.Second)
	l.note(&v1alpha2.Switchover{Spec: v1alpha2.SwitchoverSpec{Outcome: Running}}, func() []recordCopy {
		return []recordCopy{{recordPlace{RecordsTarget, "api"}, nil}}
	}, false)
	first := <-out
	mu.Lock()
	clock = clock.Add(time.Second)
	mu.Unlock()
	select {
	case again := <-out:
		if !again.Spec.Updated.After(first.Spec.Updated.Time) {
			t.Fatalf("the record again at %v after %v", again.Spec.Updated, first.Spec.Updated)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no record again")
	}
}

// A plan that writes its record into one cluster names that cluster's API binding.
func TestRecordsIntoAClusterWithoutItsBindingIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(strings.Replace(enginePlan, "  mode: fresh\n", "  mode: fresh\n  records: source\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := Load([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	if problems := strings.Join(Validate(b), "; "); !strings.Contains(problems, "records: source writes the run's record into the source, which has no apiBinding") {
		t.Fatalf("problems: %s", problems)
	}
}
