package repository

import "time"

// PreservationRecordName is the object of a preservation that says what was preserved, by whom and why.
const PreservationRecordName = "preservation.json"

// PreservationPrefix is where a preservation lies in its class's bucket: <cluster>/<namespace>/<uid>/. Below it, its
// objects have the keys they have in the repositories, and its record is PreservationRecordName.
func PreservationPrefix(cluster, namespace, uid string) string {
	return cluster + "/" + namespace + "/" + uid + "/"
}

// PreservationRecord is a preservation's record, stored unencrypted beside its copy and locked like it.
type PreservationRecord struct {
	Cluster     string    `json:"cluster"`
	Namespace   string    `json:"namespace"`
	Name        string    `json:"name"`
	UID         string    `json:"uid"`
	DataSet     string    `json:"dataSet"`
	Point       string    `json:"point"`
	Run         string    `json:"run"`
	Class       string    `json:"class"`
	Reason      string    `json:"reason"`
	RequestedBy string    `json:"requestedBy"`
	Created     time.Time `json:"created"`
}
