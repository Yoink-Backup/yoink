package api

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// MaxImportFor is the longest an import (ImportSpec) lasts after it was created.
const MaxImportFor = 24 * time.Hour

// RestoreImport is a Restore's import (spec.import): a ClusterBackupImport, the other cluster's data set it lists
// (<namespace>/<name>) and that data set's point, which the Restore restores into its DataSet's own store; Replace has
// the procedure's into steps replace what that store holds ($(restore.replace)).
type RestoreImport struct {
	Name    string `json:"name"`
	DataSet string `json:"dataSet"`
	Point   string `json:"point"`
	Replace bool   `json:"replace,omitempty"`
}

// ImportSpec is a ClusterBackupImport's spec: the right, for at most MaxImportFor, to restore the listed data sets of
// another cluster's repositories into the listed data sets of this cluster.
type ImportSpec struct {
	SourceCluster  string             `json:"sourceCluster"`
	Repositories   []ImportRepository `json:"repositories"`
	CredentialsRef struct {
		Name string `json:"name"`
	} `json:"credentialsRef"`
	KeysRef struct {
		Name string `json:"name"`
	} `json:"keysRef"`
	DataSets []ImportPair `json:"dataSets"`
	Expires  string       `json:"expires"`
}

// ImportRepository is one of the other cluster's repositories: <region>/<bucket> of its points and of its objects, and
// the S3 endpoint that serves them.
type ImportRepository struct {
	Site         string `json:"site"`
	Bucket       string `json:"bucket"`
	ObjectBucket string `json:"objectBucket,omitempty"`
	Endpoint     string `json:"endpoint"`
	PathStyle    bool   `json:"pathStyle,omitempty"`
}

// ImportPair is one pair of the other cluster's data set and this cluster's, each <namespace>/<name>.
type ImportPair struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ErrImportExpired refuses an import past its end.
var ErrImportExpired = errors.New("the import has expired")

// Usable checks that an import created at created serves at now: it ends at most MaxImportFor after it was created,
// and has not ended.
func (s ImportSpec) Usable(created, now time.Time) error {
	expires, err := time.Parse(time.RFC3339, s.Expires)
	if err != nil {
		return fmt.Errorf("the import's expires: %w", err)
	}
	if expires.After(created.Add(MaxImportFor)) {
		return fmt.Errorf("the import expires %s, more than %s after it was created", s.Expires, MaxImportFor)
	}
	if !now.Before(expires) {
		return ErrImportExpired
	}
	return nil
}

// Lists reports whether the import lists the pair of the other cluster's data set from and this cluster's data set to.
func (s ImportSpec) Lists(from, to string) bool {
	return slices.Contains(s.DataSets, ImportPair{From: from, To: to})
}

// ListsFrom reports whether the import lists the other cluster's data set from with any data set of this cluster.
func (s ImportSpec) ListsFrom(from string) bool {
	return slices.ContainsFunc(s.DataSets, func(p ImportPair) bool { return p.From == from })
}

// ImportOf reads a ClusterBackupImport object: its spec and when it was created.
func ImportOf(obj *unstructured.Unstructured) (ImportSpec, time.Time, error) {
	var spec ImportSpec
	if err := Decode(obj.Object, &spec, "spec"); err != nil {
		return spec, time.Time{}, err
	}
	if obj.GetDeletionTimestamp() != nil {
		return spec, time.Time{}, fmt.Errorf("the import %s is being deleted", obj.GetName())
	}
	return spec, obj.GetCreationTimestamp().Time, nil
}
