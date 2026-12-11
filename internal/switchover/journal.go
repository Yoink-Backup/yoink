package switchover

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1alpha2 "github.com/Yoink-Backup/yoink/internal/api/v1alpha2"
)

// JournalFile is the run's journal in its directory.
const JournalFile = "switchover.json"

// Step and run states.
const (
	Pending    = "Pending"
	Running    = "Running"
	Succeeded  = "Succeeded"
	Failed     = "Failed"
	Skipped    = "Skipped"
	Undone     = "Undone"
	Stopped    = "Stopped"
	RolledBack = "RolledBack"
	// Interrupted is a step, phase or run that a signal (Ctrl-C, SIGTERM) stopped: no failure, resumed with the same
	// directory.
	Interrupted = "Interrupted"
)

// Journal is a run's record: what ran, when, with which result, who confirmed what. A run resumes from it; outputs
// marked secret are never in it.
type Journal struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	Mode    string `json:"mode"`
	Plan    struct {
		Name   string            `json:"name"`
		Digest string            `json:"digest"`
		Phases map[string]string `json:"phases"`
		// Steps are the digests of each step (<phase>.<step>), by which a resumed run tells which steps a changed plan
		// changed; a journal of an older program has none.
		Steps map[string]string `json:"steps,omitempty"`
	} `json:"plan"`
	Source  ClusterRecord `json:"source"`
	Target  ClusterRecord `json:"target"`
	Phases  []PhaseRecord `json:"phases"`
	Rolled  []string      `json:"rolledBack,omitempty"`
	Retired bool          `json:"retired,omitempty"`
	Outcome string        `json:"outcome"`
	Started time.Time     `json:"started"`
	Ended   *time.Time    `json:"ended,omitempty"`
	Leases  []string      `json:"leases,omitempty"`
	// TargetGone is the proof that the target no longer exists, which a discard's goneWhen check gave while the
	// target's API did not answer: the discard went on without the target's platform check and lease.
	TargetGone *TargetGone `json:"targetGone,omitempty"`
	// Checks are what each command did with the clusters of the plan's API bindings before it acted: checked their
	// platform and took their lease, or skipped one, with the reason.
	Checks []ClusterCheck `json:"checks,omitempty"`
	// Builds are the Yoink! builds the run's commands ran, each from when it first ran: one for a run that one build
	// ran throughout, so a hosting can keep the target's platform on that build while the run lasts; a journal of an
	// older program has none.
	Builds []RunBuild `json:"builds,omitempty"`
	// Abandonment is the run's abandonment (switchover abandon), which closed it: no command takes it again.
	Abandonment *Abandonment `json:"abandoned,omitempty"`
	// Attempt is the number of the run's current attempt at the phases after provision: 0 or 1 for the first, one more
	// for each rerun (switchover rerun), whose phases then include reset.
	Attempt int `json:"attempt,omitempty"`
	// Attempts are the run's earlier attempts at the phases after provision, oldest first, each with its steps as they
	// ran and the undo a rerun took of its actions.
	Attempts []AttemptRecord `json:"attempts,omitempty"`
	Extra    json.RawMessage `json:"extra,omitempty"`
}

// Abandonment is who gave a run up and when, and the actions (<phase>.<step>) whose effects they left without
// their undo (--leave-effects).
type Abandonment struct {
	By          string    `json:"by"`
	At          time.Time `json:"at"`
	LeftEffects []string  `json:"leftEffects,omitempty"`
}

// refuseAbandoned refuses a command of a run that was abandoned.
func (j *Journal) refuseAbandoned() error {
	if j.Abandonment != nil {
		return fmt.Errorf("the run %s was abandoned: start a new run in a new directory", j.ID)
	}
	return nil
}

// AttemptRecord is one earlier attempt of a run at the phases after provision, closed by a rerun: its number, how it
// stood, the phases as they ran (each action a rerun undid as Undone), who started the rerun that closed it with
// their confirmation, and whether the undo of its actions is complete.
type AttemptRecord struct {
	Attempt      int           `json:"attempt"`
	Outcome      string        `json:"outcome"`
	Closed       time.Time     `json:"closed"`
	Confirmation *Confirmation `json:"confirmation,omitempty"`
	Phases       []PhaseRecord `json:"phases"`
	// Undone says that the rerun took back every action of the attempt that has an undo; a rerun stopped before that
	// finishes it first when the run goes on.
	Undone bool `json:"undone,omitempty"`
}

// attempt is the number of the run's current attempt, 1 for the first.
func (j *Journal) attempt() int { return max(1, j.Attempt) }

// RunBuild is a Yoink! build of a run's commands (its version, 0.0.0-main.g<commit> for a build of main) and when
// it first ran one.
type RunBuild struct {
	Build string    `json:"build"`
	From  time.Time `json:"from"`
}

// lastBuild is the build of the run's latest command, empty when the journal records none.
func (j *Journal) lastBuild() string {
	if len(j.Builds) == 0 {
		return ""
	}
	return j.Builds[len(j.Builds)-1].Build
}

// ClusterRecord is a cluster of the run.
type ClusterRecord struct {
	Cluster string            `json:"cluster"`
	Points  map[string]string `json:"points,omitempty"`
}

// PhaseRecord is one phase's steps as they ran.
type PhaseRecord struct {
	Name  string       `json:"name"`
	State string       `json:"state"`
	Steps []StepRecord `json:"steps"`
}

// StepRecord is one step as it ran.
type StepRecord struct {
	Name         string            `json:"name"`
	Type         string            `json:"type"`
	Action       string            `json:"action,omitempty"`
	Image        string            `json:"image,omitempty"`
	State        string            `json:"state"`
	Attempts     []Attempt         `json:"attempts,omitempty"`
	Outputs      map[string]string `json:"outputs,omitempty"`
	Undo         string            `json:"undo,omitempty"`
	Confirmation []Confirmation    `json:"confirmations,omitempty"`
	Error        string            `json:"error,omitempty"`
	// Reason and Message are a step's that succeeded with a reason to note, such as a restore that restored nothing
	// (api.RestoredNothing): its state stays Succeeded, and the reason says what to know about it.
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// EarlierPlan is the digest of the plan a step ran under, when a discard or a rollback took a plan that changed the
	// definition of the step since (checkPlan): one that completed, or a failed or an interrupted action with an undo.
	// The step ran as that plan defined it; a rollback undoes it as the plan now defines it.
	EarlierPlan string `json:"earlierPlan,omitempty"`
}

// earlierPlanStep is the first step (<phase>.<step>) that ran under an earlier plan than the run's, empty when none did.
func (j *Journal) earlierPlanStep() string {
	for _, p := range j.Phases {
		for _, s := range p.Steps {
			if s.EarlierPlan != "" {
				return p.Name + "." + s.Name
			}
		}
	}
	return ""
}

// Attempt is one try of a step.
type Attempt struct {
	Kind     string     `json:"kind,omitempty"`
	Started  time.Time  `json:"started"`
	Ended    *time.Time `json:"ended,omitempty"`
	ExitCode *int       `json:"exitCode,omitempty"`
}

// Confirmation is who confirmed what and when.
type Confirmation struct {
	Point  string    `json:"point"`
	By     string    `json:"by"`
	At     time.Time `json:"at"`
	Phrase string    `json:"phrase"`
}

// NewRunID is a run's ID: the time it started and four random hex digits.
func NewRunID(now time.Time) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return "sw-" + strings.ToLower(now.UTC().Format("20060102t150405z")) + "-" + hex.EncodeToString(b[:])
}

// ReadJournal reads a run's journal from its directory; os.ErrNotExist when the directory holds none.
func ReadJournal(dir string) (*Journal, error) {
	raw, err := os.ReadFile(filepath.Join(dir, JournalFile))
	if err != nil {
		return nil, err
	}
	var j Journal
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("the journal %s: %w", filepath.Join(dir, JournalFile), err)
	}
	if j.Version != 1 {
		return nil, fmt.Errorf("the journal is of version %d, which this program does not know", j.Version)
	}
	return &j, nil
}

// write saves the journal atomically, so that an interrupted write leaves the previous one.
func (j *Journal) write(dir string) error {
	raw, err := json.MarshalIndent(j, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, JournalFile+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, JournalFile))
}

func (j *Journal) phase(name string) *PhaseRecord {
	for i := range j.Phases {
		if j.Phases[i].Name == name {
			return &j.Phases[i]
		}
	}
	j.Phases = append(j.Phases, PhaseRecord{Name: name, State: Pending})
	return &j.Phases[len(j.Phases)-1]
}

// findStep is the record of the step of that name, nil when it never ran.
func (p *PhaseRecord) findStep(name string) *StepRecord {
	for i := range p.Steps {
		if p.Steps[i].Name == name {
			return &p.Steps[i]
		}
	}
	return nil
}

func (p *PhaseRecord) step(name, typ string) *StepRecord {
	for i := range p.Steps {
		if p.Steps[i].Name == name {
			return &p.Steps[i]
		}
	}
	p.Steps = append(p.Steps, StepRecord{Name: name, Type: typ, State: Pending})
	return &p.Steps[len(p.Steps)-1]
}

// phaseDigests are the digests of each phase's steps with what they execute (Bundle.digestOf), which tell a plan
// changed in a phase a run started from one changed in a phase it has not.
func phaseDigests(b *Bundle) map[string]string {
	out := map[string]string{}
	for _, phase := range allPhases {
		out[phase] = b.digestOf(append([]v1alpha2.SwitchoverPlanStep{}, PhaseSteps(b.Plan, phase)...))
	}
	return out
}

// stepDigests are the digests of the plan's steps by <phase>.<step>, each as its phase's digest covers it.
func stepDigests(b *Bundle) map[string]string {
	out := map[string]string{}
	for _, phase := range allPhases {
		for _, s := range PhaseSteps(b.Plan, phase) {
			out[phase+"."+s.Name] = b.digestOf([]v1alpha2.SwitchoverPlanStep{s})
		}
	}
	return out
}

var errInterrupted = errors.New("interrupted")

// TargetGone is a gone check's proof that the target no longer exists: the target, the check's action and step, its
// output as the evidence, and when.
type TargetGone struct {
	Cluster  string    `json:"cluster"`
	Step     string    `json:"step"`
	Action   string    `json:"action"`
	Evidence string    `json:"evidence"`
	At       time.Time `json:"at"`
}

// ClusterCheck is a command's handling of the cluster of an API binding: checked (its platform fits and, with a lease
// keeper, its lease is held), leased (a run's source that no step left reaches: its lease held, its platform not
// checked) or skipped (neither), with the reason.
type ClusterCheck struct {
	Command string    `json:"command"`
	Binding string    `json:"binding"`
	Outcome string    `json:"outcome"`
	Reason  string    `json:"reason,omitempty"`
	At      time.Time `json:"at"`
}
