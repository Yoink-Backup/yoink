package externalpoints_test

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yoink-Backup/yoink/internal/externalpoints"
)

// The fake provider's answers: the copy a restore makes, first reachable publicly, then only privately.
const (
	copyMade    = `{"id": "copy-1", "name": "yoink-copy-0a1b2c3d4e5f", "source": {"id": "live-1"}}`
	copyPublic  = `{"id": "copy-1", "endpoints": [{"ip": "203.0.113.7", "port": 5432, "public": {}}]}`
	copyPrivate = `{"id": "copy-1", "endpoints": [{"ip": "10.0.0.7", "port": 5432, "private": {"network": "n-1"}}]}`
)

const copyName = "yoink-copy-0a1b2c3d4e5f"

var copyMapping = externalpoints.CopyMapping{From: "copy.json", ID: "id", Name: "name",
	State: &externalpoints.CopyStateMapping{From: "ready.json", Outputs: map[string]string{"host": "endpoints.0.ip", "port": "endpoints.0.port"},
		Public: &externalpoints.Condition{Items: "endpoints", Path: "public"}},
	Inspect: &externalpoints.InspectMapping{From: "inspected.json", ID: "id", Name: "name"}}

// inspected is what the fake provider shows of the copy when an inspect reads it by its ID.
const inspected = `{"id": "copy-1", "name": "` + copyName + `"}`

// provider writes a fake provider's answer and returns the step that prints it into a file of /work.
func provider(t *testing.T, action, step, answer, stdout string, args ...string) externalpoints.ActionPlan {
	t.Helper()
	src := filepath.Join(t.TempDir(), "answer.json")
	if err := os.WriteFile(src, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	return externalpoints.ActionPlan{Action: action, Step: step, Copy: &copyMapping, CopyName: copyName,
		StepPlan: externalpoints.StepPlan{Exec: append([]string{tool(t)}, args...), Env: map[string]string{"LIST_TOOL": src}, Stdout: stdout}}
}

func report(t *testing.T, work string) (externalpoints.RunReport, error) {
	t.Helper()
	var out bytes.Buffer
	failed := externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &copyMapping, CopyName: copyName}, work, &out)
	got, err := externalpoints.ReadRunReport(&out)
	if err != nil {
		t.Fatalf("the report does not read back: %v", err)
	}
	return got, failed
}

// A restore's steps make the copy and close its public endpoint; the report names the copy, what its maker says of it
// and from when to when it was reachable publicly.
func TestARestoreReportsItsCopyAndWhenItBecamePrivate(t *testing.T) {
	work := t.TempDir()
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(30 * time.Second); return clock }
	for _, plan := range []externalpoints.ActionPlan{
		provider(t, "restore", "restore-1", copyMade, "/work/copy.json"),
		inspectStep(t, "restore-2", "restore", inspected, ""),
		provider(t, "restore", "restore-2", copyPublic, "/work/public.json", "endpoint", "create", "$(copy.id)"),
		inspectStep(t, "restore-3", "restore", inspected, ""),
		provider(t, "restore", "restore-3", copyPrivate, "/work/ready.json", "get", "$(copy.id)"),
	} {
		if err := externalpoints.RunAction(t.Context(), plan, work, os.Stdout, os.Stderr, now); err != nil {
			t.Fatal(err)
		}
	}
	got, failed := report(t, work)
	if failed != nil || got.Failed != nil || got.Copy == nil {
		t.Fatalf("report: %+v, %v", got, failed)
	}
	c := got.Copy
	if c.ID != "copy-1" || c.Name != copyName || c.Public || c.Outputs["host"] != "10.0.0.7" || c.Outputs["port"] != "5432" {
		t.Fatalf("copy: %+v", c)
	}
	// the copy counts as exposed from the start of the step that made it to the end of the step that showed it private:
	// five readings of the clock, with the inspects between the steps
	if exposed := c.PrivateSince.Sub(c.Created); exposed != 150*time.Second {
		t.Fatalf("exposed %s (created %s, private since %s)", exposed, c.Created, c.PrivateSince)
	}
}

// A copy whose maker still reports a public endpoint, or of which no step read the state, counts as public.
func TestACopyThatWasNeverShownPrivateCountsAsPublic(t *testing.T) {
	for name, steps := range map[string][]string{"still public": {copyMade, copyPublic}, "state never read": {copyMade}} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			files := []string{"/work/copy.json", "/work/ready.json"}
			for i, answer := range steps {
				if err := externalpoints.RunAction(t.Context(), provider(t, "restore", "restore", answer, files[i]), work, os.Stdout, os.Stderr, time.Now); err != nil {
					t.Fatal(err)
				}
			}
			got, _ := report(t, work)
			if got.Copy == nil || !got.Copy.Public || !got.Copy.PrivateSince.IsZero() {
				t.Fatalf("copy: %+v", got.Copy)
			}
		})
	}
}

// A restore step that fails ends the steps after it, and the report still names the copy made so far, so it can be
// released; the report's own outcome is the failure.
func TestAFailedRestoreStepStillReportsTheCopy(t *testing.T) {
	work := t.TempDir()
	if err := externalpoints.RunAction(t.Context(), provider(t, "restore", "restore-1", copyMade, "/work/copy.json"), work, os.Stdout, os.Stderr, time.Now); err != nil {
		t.Fatal(err)
	}
	failing := provider(t, "restore", "restore-2", "", "/work/public.json")
	failing.Env["LIST_TOOL"] = "fail"
	var stderr bytes.Buffer
	if err := externalpoints.RunAction(t.Context(), failing, work, os.Stdout, &stderr, time.Now); err != nil {
		t.Fatalf("a failed restore step ends its container, not the Pod: %v", err)
	}
	if !strings.Contains(stderr.String(), "the provider refused the key") {
		t.Fatalf("the tool's own words are missing: %q", stderr.String())
	}
	// the step after the failed one does not run
	after := provider(t, "restore", "restore-3", copyPrivate, "/work/ready.json")
	if err := externalpoints.RunAction(t.Context(), after, work, os.Stdout, os.Stderr, time.Now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "ready.json")); err == nil {
		t.Fatal("a step ran after a failed one")
	}
	got, failed := report(t, work)
	if failed == nil || got.Failed == nil || got.Failed.Step != "restore-2" || !strings.Contains(got.Failed.Message, "exit status 3") {
		t.Fatalf("failure: %+v, %v", got.Failed, failed)
	}
	if got.Copy == nil || got.Copy.ID != "copy-1" || !got.Copy.Public {
		t.Fatalf("copy: %+v", got.Copy)
	}
}

// The copy a restore step reports must carry the name the coordinator gave it: a mapping that reads another object's
// ID, such as the live store's, yields no copy at all, so nothing of it can ever reach a release.
func TestACopyUnderAnotherNameIsNoCopy(t *testing.T) {
	for name, answer := range map[string]string{
		"another object's name": `{"id": "live-1", "name": "orders"}`,
		"no name":               `{"id": "live-1"}`,
		"no id":                 `{"name": "` + copyName + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			if err := externalpoints.RunAction(t.Context(), provider(t, "restore", "restore-1", answer, "/work/copy.json"), work, os.Stdout, os.Stderr, time.Now); err != nil {
				t.Fatal(err)
			}
			got, failed := report(t, work)
			if failed == nil || got.Copy != nil || got.Failed == nil {
				t.Fatalf("report: %+v, %v", got, failed)
			}
		})
	}
}

// CheckCopy is the release's guard: only a copy under the coordinator's own name and prefix, with an ID that is none
// of the store's or the point's.
func TestOnlyTheRunsOwnCopyPassesTheReleaseGuard(t *testing.T) {
	good := externalpoints.Copy{ID: "copy-1", Name: copyName}
	if err := externalpoints.CheckCopy(good, copyName, "live-1", "point-1"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		copy     externalpoints.Copy
		expected string
	}{
		"no id":                   {externalpoints.Copy{Name: copyName}, copyName},
		"the store's own id":      {externalpoints.Copy{ID: "live-1", Name: copyName}, copyName},
		"the point's id":          {externalpoints.Copy{ID: "point-1", Name: copyName}, copyName},
		"another run's copy":      {externalpoints.Copy{ID: "copy-2", Name: "yoink-copy-ffffffffffff"}, copyName},
		"a name without a prefix": {externalpoints.Copy{ID: "copy-1", Name: "orders"}, "orders"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := externalpoints.CheckCopy(c.copy, c.expected, "live-1", "point-1"); err == nil {
				t.Fatal("the guard let it pass")
			}
		})
	}
	if got := externalpoints.CopyName("0A1B2C3D-4e5f-6789"); got != copyName {
		t.Fatalf("copy name %q", got)
	}
}

// A release step refuses to start without the copy's ID and its prefixed name, whatever its command says, and a step
// that still names a value nobody gave it never starts its tool.
func TestAReleaseStepRefusesWhatIsNotACopy(t *testing.T) {
	for name, plan := range map[string]externalpoints.ActionPlan{
		"no id":         {Action: "release", CopyName: copyName, StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "delete"}}},
		"no prefix":     {Action: "release", CopyName: "orders", CopyID: "live-1", StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "delete", "live-1"}}},
		"unknown value": {Action: "release", CopyName: copyName, CopyID: "copy-1", StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "delete", "$(point.id)"}}},
	} {
		t.Run(name, func(t *testing.T) {
			plan.Env = map[string]string{"LIST_TOOL": "fail"}
			var stderr bytes.Buffer
			err := externalpoints.RunAction(t.Context(), plan, t.TempDir(), os.Stdout, &stderr, time.Now)
			if err == nil || strings.Contains(stderr.String(), "the provider refused the key") {
				t.Fatalf("the release step ran its tool: %v, %q", err, stderr.String())
			}
		})
	}
	// a verify or release step that fails fails its container: nothing runs after it
	plan := externalpoints.ActionPlan{Action: "release", CopyName: copyName, CopyID: "copy-1",
		StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "delete", "copy-1"}, Env: map[string]string{"LIST_TOOL": "fail"}}}
	if err := externalpoints.RunAction(t.Context(), plan, t.TempDir(), os.Stdout, os.Stderr, time.Now); err == nil {
		t.Fatal("a failed release step reported success")
	}
}

// A step that outlives its time is ended, and a restore still reports.
func TestAStepThatOutlivesItsTimeIsEnded(t *testing.T) {
	work := t.TempDir()
	plan := externalpoints.ActionPlan{Action: "restore", Step: "restore-1", Copy: &copyMapping, CopyName: copyName, TimeoutSeconds: 1,
		StepPlan: externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": "hang"}, Stdout: "/work/copy.json"}}
	started := time.Now()
	if err := externalpoints.RunAction(t.Context(), plan, work, os.Stdout, os.Stderr, time.Now); err != nil {
		t.Fatal(err)
	}
	if time.Since(started) > 20*time.Second {
		t.Fatal("the step was not ended")
	}
	got, failed := report(t, work)
	if failed == nil || got.Failed == nil || got.Failed.Step != "restore-1" {
		t.Fatalf("report: %+v", got)
	}
}

// A point carries the further values its maker lists with it, which a restore step reads as $(point.outputs.<name>),
// and a path may name an item of a list by its position.
func TestAPointCarriesItsDeclaredOutputs(t *testing.T) {
	m := externalpoints.Mapping{Points: externalpoints.PointsMapping{From: "s.json", ID: "id", Resource: "instance", CreatedAt: "created",
		Outputs: map[string]string{"size": "node.type", "first": "tags.0"}}}
	l, err := externalpoints.Map(m, map[string][]byte{"s.json": []byte(`[{"id": "p1", "instance": "i1", "created": "2026-12-01T10:00:00Z", "node": {"type": "small"}, "tags": ["a", "b"]}]`)})
	if err != nil {
		t.Fatal(err)
	}
	if o := l.Points[0].Outputs; o["size"] != "small" || o["first"] != "a" {
		t.Fatalf("outputs: %v", o)
	}
}

// A close step starts only for the run's own copy, as a release step does, and the close's report says what the file
// its steps wrote again shows of the copy: private once its maker lists no public endpoint, public until then and
// while no step wrote the file.
func TestACloseStartsOnlyForACopyAndReportsWhetherItIsStillPublic(t *testing.T) {
	for name, plan := range map[string]externalpoints.ActionPlan{
		"no id":     {Action: "close", CopyName: copyName, StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "endpoint", "delete"}}},
		"no prefix": {Action: "close", CopyName: "orders", CopyID: "live-1", StepPlan: externalpoints.StepPlan{Exec: []string{tool(t), "endpoint", "delete", "live-1"}}},
	} {
		plan.Env = map[string]string{"LIST_TOOL": "fail"}
		var stderr bytes.Buffer
		if err := externalpoints.RunAction(t.Context(), plan, t.TempDir(), os.Stdout, &stderr, time.Now); err == nil || strings.Contains(stderr.String(), "the provider refused the key") {
			t.Fatalf("%s: the close step ran its tool: %v, %q", name, err, stderr.String())
		}
	}
	closed := func(answers ...string) (externalpoints.RunReport, error) {
		work := t.TempDir()
		for _, answer := range answers {
			guard := inspectStep(t, "close-1", "close", inspected, "")
			plan := provider(t, "close", "close-1", answer, "/work/ready.json", "get", "copy-1")
			guard.Copy, guard.CopyID, plan.Copy, plan.CopyID = nil, "copy-1", nil, "copy-1"
			for _, p := range []externalpoints.ActionPlan{guard, plan} {
				if err := externalpoints.RunAction(t.Context(), p, work, os.Stdout, os.Stderr, time.Now); err != nil {
					t.Fatal(err)
				}
			}
		}
		var out bytes.Buffer
		failed := externalpoints.ReportRun(externalpoints.ReportPlan{State: copyMapping.State, CopyName: copyName, CopyID: "copy-1"}, work, &out)
		got, err := externalpoints.ReadRunReport(&out)
		if err != nil {
			t.Fatalf("the report does not read back: %v", err)
		}
		return got, failed
	}
	if got, failed := closed(copyPrivate); failed != nil || got.Copy == nil || got.Copy.Public || got.Copy.ID != "copy-1" || got.Copy.Outputs["port"] != "5432" {
		t.Fatalf("a closed copy: %+v, %v", got.Copy, failed)
	}
	if got, _ := closed(copyPublic); got.Copy == nil || !got.Copy.Public {
		t.Fatalf("a copy that is still public: %+v", got.Copy)
	}
	if got, _ := closed(); got.Copy == nil || !got.Copy.Public {
		t.Fatalf("a copy whose state no close step wrote: %+v", got.Copy)
	}
	// a report is never of anything but a copy
	var out bytes.Buffer
	if err := externalpoints.ReportRun(externalpoints.ReportPlan{State: copyMapping.State, CopyName: "orders", CopyID: "live-1"}, t.TempDir(), &out); err == nil {
		t.Fatal("a close reported on what is no copy")
	}
}

// A listing holds the copies restores made when the procedure says where its maker lists them: only what carries the
// platform's own name of a copy, never a live store, each with whether it is reachable publicly. The report reads
// back with them.
func TestAListingHoldsTheCopiesRestoresMade(t *testing.T) {
	m := externalpoints.Mapping{Points: externalpoints.PointsMapping{From: "s.json", ID: "id", Resource: "instance", CreatedAt: "created"},
		Copies: &externalpoints.CopiesMapping{From: "i.json", Items: "instances", ID: "id", Name: "name", Public: &externalpoints.Condition{Items: "endpoints", Path: "public"}}}
	files := map[string][]byte{"s.json": []byte(`[]`), "i.json": []byte(`{"instances": [
		{"id": "live-1", "name": "orders", "endpoints": [{"public": {}}]},
		{"id": "copy-1", "name": "yoink-copy-0a1b2c3d4e5f", "endpoints": [{"public": {}}]},
		{"id": "copy-2", "name": "yoink-copy-ffffffffffff", "endpoints": [{"private": {}}]},
		{"id": "odd-1"}]}`)}
	l, err := externalpoints.Map(m, files)
	if err != nil {
		t.Fatal(err)
	}
	want := []externalpoints.ListedCopy{{ID: "copy-1", Name: "yoink-copy-0a1b2c3d4e5f", Public: true}, {ID: "copy-2", Name: "yoink-copy-ffffffffffff"}}
	if len(l.Copies) != 2 || l.Copies[0] != want[0] || l.Copies[1] != want[1] {
		t.Fatalf("copies: %+v", l.Copies)
	}
	var out bytes.Buffer
	if err := externalpoints.WriteReport(l, &out); err != nil {
		t.Fatal(err)
	}
	back, err := externalpoints.ReadReport(&out)
	if err != nil || len(back.Copies) != 2 || back.Copies[1] != want[1] {
		t.Fatalf("the report: %+v, %v", back, err)
	}
	// without a public condition every listed copy counts as public
	m.Copies.Public = nil
	if l, _ = externalpoints.Map(m, files); len(l.Copies) != 2 || !l.Copies[1].Public {
		t.Fatalf("copies: %+v", l.Copies)
	}
	// a copy without its ID fails the listing: a failed listing is no empty one
	files["i.json"] = []byte(`{"instances": [{"name": "yoink-copy-0a1b2c3d4e5f"}]}`)
	if _, err := externalpoints.Map(m, files); err == nil {
		t.Fatal("a copy without an ID was listed")
	}
}

// A copy's exposure counts from the first state file that showed it public, not from its creation: while its maker
// provisions it without an endpoint, no state shows it public, and once a state shows it private the exposure ends.
func TestACopysExposureStartsWhenAStateShowsItPublic(t *testing.T) {
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(30 * time.Second); return clock }
	provisioning := `{"id": "copy-1", "endpoints": []}`
	run := func(work string, plans ...externalpoints.ActionPlan) {
		t.Helper()
		for _, plan := range plans {
			if err := externalpoints.RunAction(t.Context(), plan, work, os.Stdout, os.Stderr, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	ready := func(answer string) []externalpoints.ActionPlan {
		return []externalpoints.ActionPlan{inspectStep(t, "restore-2", "restore", inspected, ""), provider(t, "restore", "restore-2", answer, "/work/ready.json", "get", "$(copy.id)")}
	}
	// still provisioning: no endpoint, so nothing shows it public
	work := t.TempDir()
	run(work, provider(t, "restore", "restore-1", copyMade, "/work/copy.json"))
	run(work, ready(provisioning)...)
	if got, _ := report(t, work); got.Copy == nil || !got.Copy.ShownPublic.IsZero() {
		t.Fatalf("a copy no state showed public: %+v", got.Copy)
	}
	// a state shows it public: the exposure starts at the end of that step
	work = t.TempDir()
	run(work, provider(t, "restore", "restore-1", copyMade, "/work/copy.json"))
	run(work, ready(copyPublic)...)
	got, _ := report(t, work)
	if got.Copy == nil || !got.Copy.Public || got.Copy.ShownPublic.IsZero() || !got.Copy.ShownPublic.After(got.Copy.Created) {
		t.Fatalf("a copy a state showed public: %+v", got.Copy)
	}
	// a later state shows it private: the exposure ends, and the report names no exposure
	run(work, inspectStep(t, "restore-3", "restore", inspected, ""), provider(t, "restore", "restore-3", copyPrivate, "/work/ready.json", "get", "$(copy.id)"))
	if got, failed := report(t, work); failed != nil || got.Copy == nil || got.Copy.Public || !got.Copy.ShownPublic.IsZero() || got.Copy.PrivateSince.IsZero() {
		t.Fatalf("a copy a later state showed private: %+v, %v", got.Copy, failed)
	}
}

// A copy whose maker shows a public endpoint whose access list admits only addresses within the policy's allowed
// list is restricted: reachable, but not exposed, and verify may read it. An empty access list, or one with any
// address beyond the allowed list, leaves it public and exposed from that observation.
func TestACopyWhoseAccessListStaysWithinTheAllowedAddressesIsRestricted(t *testing.T) {
	mapping := copyMapping
	state := *mapping.State
	state.Restricted = &externalpoints.RestrictionMapping{Items: "acl", Address: "ip"}
	state.AllowedAddresses = []string{"192.0.2.0/24", "2001:db8:1::/56"}
	mapping.State = &state
	withACL := func(rules ...string) string {
		var items []string
		for _, r := range rules {
			items = append(items, `{"ip": "`+r+`"}`)
		}
		return `{"id": "copy-1", "endpoints": [{"ip": "203.0.113.7", "port": 5432, "public": {}}], "acl": [` + strings.Join(items, ", ") + `]}`
	}
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(30 * time.Second); return clock }
	step := func(name, answer, stdout string, args ...string) externalpoints.ActionPlan {
		p := provider(t, "restore", name, answer, stdout, args...)
		p.Copy = &mapping
		return p
	}
	guard := func(name string) externalpoints.ActionPlan {
		p := inspectStep(t, name, "restore", inspected, "")
		p.Copy = &mapping
		return p
	}
	readBack := func(work string) *externalpoints.Copy {
		t.Helper()
		var out bytes.Buffer
		_ = externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &mapping, CopyName: copyName}, work, &out)
		got, err := externalpoints.ReadRunReport(&out)
		if err != nil || got.Copy == nil {
			t.Fatalf("report: %+v, %v", got, err)
		}
		return got.Copy
	}
	run := func(work string, plans ...externalpoints.ActionPlan) {
		t.Helper()
		for _, p := range plans {
			if err := externalpoints.RunAction(t.Context(), p, work, os.Stdout, os.Stderr, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	// a deny-all list, then the allowed addresses: restricted throughout, never exposed
	work := t.TempDir()
	run(work, step("restore-1", copyMade, "/work/copy.json"), guard("restore-2"), step("restore-2", withACL(), "/work/ready.json", "get", "$(copy.id)"))
	if c := readBack(work); c.Restricted {
		t.Fatalf("an empty list while the endpoint is public is no restriction: %+v", c)
	}
	work = t.TempDir()
	run(work, step("restore-1", copyMade, "/work/copy.json"), guard("restore-2"), step("restore-2", withACL("192.0.2.10/32", "2001:db8:1:5::/64", "192.0.2.77"), "/work/ready.json", "get", "$(copy.id)"))
	if c := readBack(work); !c.Public || !c.Restricted || !c.ShownPublic.IsZero() {
		t.Fatalf("a copy within the allowed addresses: %+v", c)
	}
	// the list widens to every address: exposed from that observation
	run(work, guard("restore-3"), step("restore-3", withACL("192.0.2.10/32", "0.0.0.0/0"), "/work/ready.json", "get", "$(copy.id)"))
	if c := readBack(work); c.Restricted || c.ShownPublic.IsZero() {
		t.Fatalf("a copy open to every address: %+v", c)
	}
	// one address beyond the list, and an empty list, are exposed too
	for name, answer := range map[string]string{"beyond": withACL("192.0.2.10/32", "198.51.100.0/24"), "empty": withACL(), "wider": withACL("192.0.2.0/23")} {
		work := t.TempDir()
		run(work, step("restore-1", copyMade, "/work/copy.json"), guard("restore-2"), step("restore-2", answer, "/work/ready.json", "get", "$(copy.id)"))
		if c := readBack(work); c.Restricted || c.ShownPublic.IsZero() {
			t.Fatalf("%s: %+v", name, c)
		}
	}
}

// A listing tells a listed copy whose access list admits only the allowed addresses: the access lists stand in a file
// that maps each copy's ID to its list, as a step for each listed copy writes it. A copy without a list there, one
// with an address beyond the allowed ones and one with an empty list are not restricted; a private one never is.
func TestAListingTellsTheCopiesRestrictedToTheAllowedAddresses(t *testing.T) {
	m := externalpoints.Mapping{Points: externalpoints.PointsMapping{From: "s.json", ID: "id", Resource: "instance", CreatedAt: "created"},
		Copies: &externalpoints.CopiesMapping{From: "i.json", ID: "id", Name: "name", Public: &externalpoints.Condition{Items: "endpoints", Path: "public"},
			Restricted: &externalpoints.RestrictionMapping{From: "acls.json", Address: "ip"}, AllowedAddresses: []string{"192.0.2.0/24"}}}
	files := map[string][]byte{"s.json": []byte(`[]`), "i.json": []byte(`[
		{"id": "copy-1", "name": "yoink-copy-000000000001", "endpoints": [{"public": {}}]},
		{"id": "copy-2", "name": "yoink-copy-000000000002", "endpoints": [{"public": {}}]},
		{"id": "copy-3", "name": "yoink-copy-000000000003", "endpoints": [{"public": {}}]},
		{"id": "copy-4", "name": "yoink-copy-000000000004", "endpoints": [{"public": {}}]},
		{"id": "copy-5", "name": "yoink-copy-000000000005", "endpoints": [{"private": {}}]}]`),
		"acls.json": []byte(`{"copy-1": [{"ip": "192.0.2.10/32"}], "copy-2": [{"ip": "192.0.2.10/32"}, {"ip": "0.0.0.0/0"}], "copy-4": [], "copy-5": [{"ip": "192.0.2.10/32"}]}`)}
	l, err := externalpoints.Map(m, files)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]externalpoints.ListedCopy{}
	for _, c := range l.Copies {
		got[c.ID] = c
	}
	if !got["copy-1"].Restricted || got["copy-2"].Restricted || got["copy-3"].Restricted || got["copy-4"].Restricted || got["copy-5"].Restricted || got["copy-5"].Public ||
		!got["copy-1"].Public || got["copy-1"].Exposed() || !got["copy-2"].Exposed() || !got["copy-3"].Exposed() || got["copy-5"].Exposed() {
		t.Fatalf("copies: %+v", l.Copies)
	}
	// without the file no copy is restricted: a listing that misses it is an error, not a reason to trust the copies
	delete(files, "acls.json")
	if _, err := externalpoints.Map(m, files); err == nil {
		t.Fatal("a listing without the file of the access lists")
	}
}

// A copy's exposure is the time its steps' state showed it admitting addresses beyond the allowed list, summed over
// every such stretch: from the end of the step whose state first showed it so to the end of the step whose state showed
// it restricted again. An open stretch is the report's ShownPublic, for the coordinator to count on.
func TestACopysExposureSumsEveryStretchBeyondTheAllowedAddresses(t *testing.T) {
	mapping := copyMapping
	state := *mapping.State
	state.Restricted = &externalpoints.RestrictionMapping{Items: "acl", Address: "ip"}
	state.AllowedAddresses = []string{"192.0.2.0/24"}
	mapping.State = &state
	withACL := func(rule string) string {
		return `{"id": "copy-1", "endpoints": [{"ip": "203.0.113.7", "port": 5432, "public": {}}], "acl": [{"ip": "` + rule + `"}]}`
	}
	// every reading of the clock is 30 seconds after the one before
	clock := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { clock = clock.Add(30 * time.Second); return clock }
	work := t.TempDir()
	run := func(plans ...externalpoints.ActionPlan) *externalpoints.Copy {
		t.Helper()
		for _, p := range plans {
			p.Copy = &mapping
			if err := externalpoints.RunAction(t.Context(), p, work, os.Stdout, os.Stderr, now); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		_ = externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &mapping, CopyName: copyName}, work, &out)
		got, err := externalpoints.ReadRunReport(&out)
		if err != nil || got.Copy == nil {
			t.Fatalf("report: %+v, %v", got, err)
		}
		return got.Copy
	}
	step := func(name, rule string) []externalpoints.ActionPlan {
		return []externalpoints.ActionPlan{inspectStep(t, name, "restore", inspected, ""), provider(t, "restore", name, withACL(rule), "/work/ready.json", "get", "$(copy.id)")}
	}
	// made at 12:00:30; open to every address from the end of restore-2 at 12:02:00
	c := run(append([]externalpoints.ActionPlan{provider(t, "restore", "restore-1", copyMade, "/work/copy.json")}, step("restore-2", "0.0.0.0/0")...)...)
	if c.ExposedSeconds != 0 || !c.ShownPublic.Equal(time.Date(2026, 12, 1, 12, 2, 0, 0, time.UTC)) {
		t.Fatalf("an open stretch: %+v", c)
	}
	// restricted at the end of restore-3, 12:03:30: 90 seconds
	if c = run(step("restore-3", "192.0.2.10/32")...); c.ExposedSeconds != 90 || !c.ShownPublic.IsZero() || !c.Restricted ||
		!c.ExposedUntil.Equal(time.Date(2026, 12, 1, 12, 3, 30, 0, time.UTC)) {
		t.Fatalf("one closed stretch: %+v", c)
	}
	// open again from 12:05:00, restricted again at 12:06:30: another 90 seconds
	run(step("restore-4", "198.51.100.0/24")...)
	if c = run(step("restore-5", "192.0.2.10/32")...); c.ExposedSeconds != 180 || !c.ShownPublic.IsZero() || !c.ExposedUntil.Equal(time.Date(2026, 12, 1, 12, 6, 30, 0, time.UTC)) {
		t.Fatalf("two closed stretches: %+v", c)
	}
}

// The copy's state may come from several files: the access list from a file of its own, whose top level is the list,
// and an output from a file of its own, such as the copy's certificate. A verify step gets such an output as a file it
// names, written before its tool starts.
func TestACopysStateComesFromSeveralFilesAndAVerifyStepGetsAnOutputAsAFile(t *testing.T) {
	mapping := copyMapping
	state := *mapping.State
	state.Restricted = &externalpoints.RestrictionMapping{From: "acl.json", Address: "ip"}
	state.FileOutputs = map[string]externalpoints.FileOutput{"ca": {From: "cert.json", Path: "content"}, "root": {From: "root.json"}}
	state.AllowedAddresses = []string{"192.0.2.0/24"}
	mapping.State = &state
	work := t.TempDir()
	step := func(name, answer, stdout string, args ...string) externalpoints.ActionPlan {
		p := provider(t, "restore", name, answer, stdout, args...)
		p.Copy = &mapping
		return p
	}
	guard := func(name string) externalpoints.ActionPlan {
		p := inspectStep(t, name, "restore", inspected, "")
		p.Copy = &mapping
		return p
	}
	for _, p := range []externalpoints.ActionPlan{
		step("restore-1", copyMade, "/work/copy.json"),
		guard("restore-2"), step("restore-2", copyPublic, "/work/ready.json", "get", "$(copy.id)"),
		guard("restore-3"), step("restore-3", `[{"ip": "192.0.2.10/32", "description": "the verifier"}]`, "/work/acl.json", "acl", "$(copy.id)"),
		guard("restore-4"), step("restore-4", `{"content": "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"}`, "/work/cert.json", "cert", "$(copy.id)"),
		// a tool that prints the value itself as one JSON string
		guard("restore-5"), step("restore-5", `"-----BEGIN CERTIFICATE-----\nMIIC\n-----END CERTIFICATE-----\n"`, "/work/root.json", "root-cert", "$(copy.id)"),
	} {
		if err := externalpoints.RunAction(t.Context(), p, work, os.Stdout, os.Stderr, time.Now); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	_ = externalpoints.ReportRun(externalpoints.ReportPlan{Copy: &mapping, CopyName: copyName}, work, &out)
	got, err := externalpoints.ReadRunReport(&out)
	if err != nil || got.Copy == nil || !got.Copy.Restricted || !strings.HasPrefix(got.Copy.Outputs["ca"], "-----BEGIN CERTIFICATE-----\n") || !strings.Contains(got.Copy.Outputs["root"], "MIIC") || got.Copy.Outputs["host"] != "203.0.113.7" {
		t.Fatalf("report: %+v, %v", got.Copy, err)
	}
	// the verify step's file holds the output; a file outside /tmp and /work is refused before the tool starts
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	verify := externalpoints.ActionPlan{Action: "verify", Step: "verify-1", Files: map[string]string{ca: got.Copy.Outputs["ca"]},
		StepPlan: externalpoints.StepPlan{Exec: []string{tool(t)}, Env: map[string]string{"LIST_TOOL": filepath.Join(dir, "ca.pem")}}}
	externalpoints.FileRoots = []string{dir}
	defer func() { externalpoints.FileRoots = nil }()
	var stdout bytes.Buffer
	if err := externalpoints.RunAction(t.Context(), verify, t.TempDir(), &stdout, os.Stderr, time.Now); err != nil || !strings.Contains(stdout.String(), "BEGIN CERTIFICATE") {
		t.Fatalf("the verify step's file: %q, %v", stdout.String(), err)
	}
	verify.Files = map[string]string{"/etc/ca.pem": "x"}
	if err := externalpoints.RunAction(t.Context(), verify, t.TempDir(), os.Stdout, os.Stderr, time.Now); err == nil {
		t.Fatal("a file outside the step's own directories was written")
	}
}

// A public condition may hold for an item that lacks a field, such as an endpoint without the private network's
// details: a tool that leaves out an empty field of a public endpoint, or names it otherwise, still shows the copy
// public, and an item it cannot tell apart counts as public too.
func TestAConditionMayHoldForAnItemThatLacksAField(t *testing.T) {
	m := externalpoints.Mapping{Points: externalpoints.PointsMapping{From: "s.json", ID: "id", Resource: "instance", CreatedAt: "created"},
		Copies: &externalpoints.CopiesMapping{From: "i.json", ID: "id", Name: "name", Public: &externalpoints.Condition{Items: "endpoints", Path: "private_network", Absent: true}}}
	files := map[string][]byte{"s.json": []byte(`[]`), "i.json": []byte(`[
		{"id": "copy-1", "name": "yoink-copy-000000000001", "endpoints": [{"ip": "203.0.113.7", "port": 2483, "name": null}]},
		{"id": "copy-2", "name": "yoink-copy-000000000002", "endpoints": [{"ip": "203.0.113.8", "load_balancer": {}}]},
		{"id": "copy-3", "name": "yoink-copy-000000000003", "endpoints": [{"ip": "10.0.0.7", "private_network": {"id": "n-1"}}]},
		{"id": "copy-4", "name": "yoink-copy-000000000004", "endpoints": [{"ip": "10.0.0.8", "private_network": {"id": "n-1"}}, {"ip": "203.0.113.9"}]},
		{"id": "copy-5", "name": "yoink-copy-000000000005", "endpoints": []}]`)}
	l, err := externalpoints.Map(m, files)
	if err != nil {
		t.Fatal(err)
	}
	public := map[string]bool{}
	for _, c := range l.Copies {
		public[c.ID] = c.Public
	}
	if want := map[string]bool{"copy-1": true, "copy-2": true, "copy-3": false, "copy-4": true, "copy-5": false}; !maps.Equal(public, want) {
		t.Fatalf("public %v, want %v", public, want)
	}
}
