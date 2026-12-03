package externalpoints

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// The coordinator's own reading of one copy between listings: the procedure's access action reads the copy by its ID
// with the policy's list credential, and AccessMapping says where its files show the object it read, whether that
// object is public and its access list. A reading counts only for the copy it was asked about; one that failed or
// showed another object leaves the copy's exposure unknown, which counts as exposed.

// ActionAccess is the access action's name, as its steps' containers carry it (access-<n>).
const ActionAccess = "access"

// AccessMapping is where the access action's files show the copy it read (externalPoints.copies.access). Restricted
// and AllowedAddresses judge the access list as for a copy's state.
type AccessMapping struct {
	From             string              `json:"from"`
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Public           *Condition          `json:"public,omitempty"`
	Restricted       *RestrictionMapping `json:"restricted,omitempty"`
	AllowedAddresses []string            `json:"allowedAddresses,omitempty"`
}

// Access is what one reading of a copy by the access action showed.
type Access struct {
	// ID and Name are the copy the reading was asked about.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Known is a reading of exactly that copy: the object its file showed has the copy's ID and name. Unknown says
	// why a reading is not; such a reading tells nothing of the copy's access.
	Known   bool   `json:"known,omitempty"`
	Unknown string `json:"unknown,omitempty"`
	// Public and Restricted are the copy's as the reading showed it, when Known.
	Public     bool `json:"public,omitempty"`
	Restricted bool `json:"restricted,omitempty"`
}

// Exposed reports whether the reading leaves the copy counted as admitting addresses beyond the allowed ones: an
// unknown reading does, as does a public copy that is not restricted.
func (a Access) Exposed() bool {
	return !a.Known || (a.Public && !a.Restricted)
}

// AccessPlan is what an access Job's report container reads: the mapping with the policy's allowed addresses, and
// the copy the Job was started for.
type AccessPlan struct {
	Access   AccessMapping `json:"access"`
	CopyID   string        `json:"copyID"`
	CopyName string        `json:"copyName"`
}

// ReadAccess reads what the access action's files in the work directory show of the plan's copy. It never fails:
// whatever keeps it from a reading of exactly that copy makes the reading unknown, with the reason.
func ReadAccess(plan AccessPlan, work string) Access {
	a := Access{ID: plan.CopyID, Name: plan.CopyName}
	unknown := func(why string) Access {
		a.Unknown = why
		return a
	}
	m := plan.Access
	if plan.CopyID == "" || !strings.HasPrefix(plan.CopyName, CopyPrefix) {
		return unknown("the reading names no copy of the platform's")
	}
	var failed StepFailure
	if readOwn(work, failedFile, &failed) {
		return unknown(fmt.Sprintf("%s failed: %s", failed.Step, failed.Message))
	}
	doc, err := document(work, m.From)
	switch {
	case err != nil:
		return unknown(err.Error())
	case doc == nil:
		return unknown(fmt.Sprintf("no access step wrote %s", m.From))
	}
	id, err := text(doc, m.ID, true)
	if err != nil {
		return unknown(fmt.Sprintf("%s: %s: %v", m.From, m.ID, err))
	}
	name, err := text(doc, m.Name, true)
	if err != nil {
		return unknown(fmt.Sprintf("%s: %s: %v", m.From, m.Name, err))
	}
	if id != plan.CopyID || name != plan.CopyName {
		return unknown(fmt.Sprintf("%s shows %s (%s), not the copy %s (%s)", m.From, name, id, plan.CopyName, plan.CopyID))
	}
	a.Known, a.Public = true, true
	if m.Public != nil {
		a.Public = m.Public.holds(doc)
	}
	if a.Public && m.Restricted != nil {
		a.Restricted = restricted(*m.Restricted, m.From, m.AllowedAddresses, work)
	}
	return a
}

// accessMarker starts the access report's one line.
const accessMarker = "yoink-access "

// ReportAccess writes the access report of the plan's copy: one marked line.
func ReportAccess(plan AccessPlan, work string, w io.Writer) error {
	raw, err := json.Marshal(ReadAccess(plan, work))
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s%s\n", accessMarker, raw)
	return err
}

// ReadAccessReport reads an access report back for the copy it was asked about. A report that holds no reading, more
// than one, or a reading of another copy is an unknown reading of that copy, never an error.
func ReadAccessReport(r io.Reader, copyID, copyName string) Access {
	unknown := Access{ID: copyID, Name: copyName, Unknown: "the access report holds no reading"}
	var got []Access
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	for scan.Scan() {
		raw, marked := bytes.CutPrefix(scan.Bytes(), []byte(accessMarker))
		if !marked {
			continue
		}
		var a Access
		if json.Unmarshal(raw, &a) != nil {
			unknown.Unknown = "the access report is no JSON"
			return unknown
		}
		got = append(got, a)
	}
	switch {
	case len(got) != 1:
		return unknown
	case got[0].ID != copyID || got[0].Name != copyName:
		unknown.Unknown = "the access report reads another copy"
		return unknown
	}
	return got[0]
}

// HoldPlan is what a restore's hold container reads: the copy's mapping and name, so it can name the copy it holds
// for, and how long it holds.
type HoldPlan struct {
	Copy     *CopyMapping `json:"copy,omitempty"`
	CopyName string       `json:"copyName"`
	Seconds  int          `json:"seconds"`
}

// holdMarker starts the line a hold container prints first: the copy the coordinator reads right away.
const holdMarker = "yoink-hold "

// HoldCopy is the copy a hold container names: its ID and name as the restore steps' files show them.
type HoldCopy struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// WriteHold writes the hold container's line naming the copy.
func WriteHold(w io.Writer, c HoldCopy) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s%s\n", holdMarker, raw)
	return err
}

// ReadHold reads the copy a hold container named from its log: ok only for exactly one line naming a copy under the
// expected name, so a log that names another object never starts a reading of it.
func ReadHold(r io.Reader, expected string) (HoldCopy, bool) {
	var got []HoldCopy
	scan := bufio.NewScanner(r)
	scan.Buffer(make([]byte, 64<<10), 1<<20)
	for scan.Scan() {
		raw, marked := bytes.CutPrefix(scan.Bytes(), []byte(holdMarker))
		if !marked {
			continue
		}
		var c HoldCopy
		if json.Unmarshal(raw, &c) != nil {
			return HoldCopy{}, false
		}
		got = append(got, c)
	}
	if len(got) != 1 || got[0].ID == "" || got[0].Name != expected || !strings.HasPrefix(expected, CopyPrefix) {
		return HoldCopy{}, false
	}
	return got[0], true
}
