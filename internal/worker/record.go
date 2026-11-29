package worker

import (
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// Check is one step of a restore test or a restore and its result; Detail holds a count or an exit status, never a tool's
// output.
type Check struct {
	Name   string `json:"name"`
	Result string `json:"result"` // PASS or FAIL
	Detail string `json:"detail,omitempty"`
}

// Record is the dated record (schema api.RecordSchema) of a restore test (type drill, under records/drill/) or of a
// Restore (type restore, under records/restore/) in the data set's place of the records' repository, which keeps it two
// years.
type Record struct {
	Schema         string     `json:"schema"`
	Type           string     `json:"type"`
	Version        string     `json:"version"`
	Run            string     `json:"run"`
	Cluster        string     `json:"cluster"`
	Namespace      string     `json:"namespace"`
	DataSet        string     `json:"dataSet"`
	Backup         string     `json:"backup"`         // the run of the backup that was restored
	Tier           string     `json:"tier,omitempty"` // the data set's tier, whose recovery targets the times are held to
	Site           string     `json:"site,omitempty"` // the site of the copy a restore test read, where it names one
	Started        time.Time  `json:"started"`
	Finished       time.Time  `json:"finished"`
	Result         string     `json:"result"` // PASS or FAIL
	Checks         []Check    `json:"checks"`
	CopyDeleted    bool       `json:"copyDeleted"`
	RTOSeconds     float64    `json:"rtoSeconds"`        // until the restored copy was verified, for a switch until the app was healthy
	DataAgeSeconds float64    `json:"dataAgeSeconds"`    // from the backup's start to the test's start, the point asked for or the request
	Mode           string     `json:"mode,omitempty"`    // a Restore's: drill, beside or switch
	Restore        string     `json:"restore,omitempty"` // the Restore a person asked for it with
	At             time.Time  `json:"at,omitzero"`       // the point in time the Restore asked for
	Target         string     `json:"target,omitempty"`  // the database beside the live one
	Steps          []api.Step `json:"steps,omitempty"`   // a switch's steps, as the person's program wrote them
}
