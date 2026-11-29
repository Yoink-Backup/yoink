// Package repository is the backup platform's storage format: how a backup lies in a bucket, so that one program
// finds and restores it from the bucket alone, without the platform, a cluster or a Git checkout.
//
// A repository is a bucket of one region and one retention class, locked in compliance mode. Its keys:
//
//	<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/data/<nnnnn>.age   the payload in parts
//	<cluster>/<namespace>/<data set>/backups/<yyyy>/<mm>/<dd>/<run>/manifest.json     written last
//	<cluster>/<namespace>/<data set>/records/<type>/<yyyy>/<mm>/<dd>/<run>.json       a restore test's or restore's record
//
// The bucket is the catalog: data sets and backups are found by listing, a backup is complete once its manifest exists,
// and nothing is ever overwritten or deleted. Each part is an age file of its own (https://age-encryption.org/v1),
// encrypted before it leaves the data's namespace to the trust zone's escrow recipient and the namespace's recipient. The
// manifest holds no data and no secret: what the backup is, its parts with their size and SHA-256, and the recipients.
// The format is part of the program's public interface: Format grows with an incompatible change, and every release reads
// every older format (docs/releasing.md).
package repository

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Format is the version of the manifest this build writes and the newest it reads (release.BackupFormat).
const Format = 1

// Object names inside a backup's directory.
const (
	ManifestName = "manifest.json"
	// CatalogName is a procedure point's frozen catalog, in clear beside its manifest: declarations only (the DataSet,
	// procedure, runtimes and target profile), which a restore needs before it can decrypt anything. The manifest's
	// check "catalog" holds its SHA-256.
	CatalogName = "catalog.json"
	// EvidenceName is a procedure point's file list, in clear beside its manifest: each file's path, length and
	// SHA-256, never its content. The manifest's check "evidence" holds its SHA-256.
	EvidenceName = "evidence.json"
	// KindProcedure is the manifest kind of a procedure run's sealed point.
	KindProcedure = "procedure"
	// PointArchive is a procedure run's sealed point: a tar of catalog.json (the frozen declarations), evidence.json
	// (what each step reported) and point/ (every captured file), restored by any procedure's restore steps.
	PointArchive = "yoink-point-tar"
	// PartSize is the most plaintext one part holds: a part is read, encrypted and uploaded whole, so this bounds a
	// worker's memory, and its grant binds the part's checksum.
	PartSize = 32 << 20
	// MaxManifest bounds a manifest every reader takes: a point's references, a chunk or an object each, about 40
	// bytes apiece, so about 800,000 of them, some 800 GiB of distinct chunks.
	MaxManifest = 32 << 20
	runLayout   = "20060102t150405z"
)

var (
	nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	runRE  = regexp.MustCompile(`^\d{8}t\d{6}z$`)
	partRE = regexp.MustCompile(`^data/\d{5}\.age$`)
	typeRE = regexp.MustCompile(`^(drill|restore)$`)
)

// DataSet names one data set: the store object (its namespace and name) in a cluster.
type DataSet struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

func (d DataSet) String() string { return d.Namespace + "/" + d.Name }

// Validate refuses names that are no Kubernetes names, so a key never leaves its data set's prefix.
func (d DataSet) Validate() error {
	for what, v := range map[string]string{"cluster": d.Cluster, "namespace": d.Namespace, "data set": d.Name} {
		if !nameRE.MatchString(v) || strings.Contains(v, "..") {
			return fmt.Errorf("%s %q is no Kubernetes name", what, v)
		}
	}
	return nil
}

// Prefix is the data set's directory in a repository.
func (d DataSet) Prefix() string { return d.Cluster + "/" + d.Namespace + "/" + d.Name + "/" }

// NewRun is the ID of a run that starts at t, e.g. 20261124t101500z: sortable, and usable in a Kubernetes name.
func NewRun(t time.Time) string { return strings.ToLower(t.UTC().Format(runLayout)) }

// RunTime is the start of a run.
func RunTime(run string) (time.Time, error) {
	if !runRE.MatchString(run) {
		return time.Time{}, fmt.Errorf("run %q is no yyyymmddThhmmssZ", run)
	}
	return time.Parse(runLayout, run)
}

// BackupDir is the directory of one backup run.
func (d DataSet) BackupDir(run string) (string, error) {
	t, err := RunTime(run)
	if err != nil {
		return "", err
	}
	return d.Prefix() + "backups/" + t.Format("2006/01/02") + "/" + run + "/", nil
}

// ObjectKey is the key of one object of a backup run: a part data/<nnnnn>.age or the manifest. Any other name is refused.
func (d DataSet) ObjectKey(run, name string) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if name != ManifestName && name != CatalogName && name != EvidenceName && !partRE.MatchString(name) {
		return "", fmt.Errorf("%q is neither a part data/<nnnnn>.age, %s, %s nor %s", name, CatalogName, EvidenceName, ManifestName)
	}
	dir, err := d.BackupDir(run)
	if err != nil {
		return "", err
	}
	return dir + name, nil
}

// PartName is the name of the n-th part.
func PartName(n int) string { return fmt.Sprintf("data/%05d.age", n) }

// RecordKey is the key of a record of type drill or restore.
func (d DataSet) RecordKey(kind, run string) (string, error) {
	if err := d.Validate(); err != nil {
		return "", err
	}
	if !typeRE.MatchString(kind) {
		return "", fmt.Errorf("record type %q is neither drill nor restore", kind)
	}
	t, err := RunTime(run)
	if err != nil {
		return "", err
	}
	return d.Prefix() + "records/" + kind + "/" + t.Format("2006/01/02") + "/" + run + ".json", nil
}

// Part is one encrypted part of a backup.
type Part struct {
	Name   string `json:"name"`   // relative to the backup's directory: data/<nnnnn>.age
	Size   int64  `json:"size"`   // of the ciphertext
	SHA256 string `json:"sha256"` // of the ciphertext, base64, as x-amz-checksum-sha256 carries it
}

// Payload is what a backup holds: its format, its parts, and the plaintext's size and SHA-256.
type Payload struct {
	Format string `json:"format"` // e.g. yoink-point-tar
	Parts  []Part `json:"parts"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest describes one backup. It is written after its last part and holds no data and no secret.
type Manifest struct {
	Format  int
	Kind    string
	DataSet DataSet
	Run     string
	Tier    string
	// IntervalSeconds is the data set's schedule when the backup was made, which the age reader compares the newest
	// backup's age with.
	IntervalSeconds int64
	Started         time.Time
	Finished        time.Time
	Program         string // the yoink version that wrote it
	// Engine names the source's engine and the tool that read it, so a restore picks a client of a fitting version.
	Engine     map[string]string
	Recipients []string // the age recipients (public keys) every part is encrypted to
	Payload    Payload
	// Checks are what the worker verified before it wrote the manifest, as numbers or short words, never data.
	Checks map[string]string
	// References are the IDs of the objects a bucket data set's run references (objects/<id>/), which every region
	// keeps locked as long as the run; none for any other kind.
	References []string
	// ReferencePartCounts holds the exact number of encrypted parts for each ID, in References order. Older manifests omit it.
	ReferencePartCounts []int
}

// manifestJSON keeps the data set flat in the file.
type manifestJSON struct {
	Format              int               `json:"format"`
	Kind                string            `json:"kind"`
	Cluster             string            `json:"cluster"`
	Namespace           string            `json:"namespace"`
	DataSet             string            `json:"dataSet"`
	Run                 string            `json:"run"`
	Tier                string            `json:"tier"`
	IntervalSeconds     int64             `json:"intervalSeconds"`
	Started             time.Time         `json:"started"`
	Finished            time.Time         `json:"finished"`
	Program             string            `json:"program"`
	Engine              map[string]string `json:"engine"`
	Recipients          []string          `json:"recipients"`
	Payload             Payload           `json:"payload"`
	Checks              map[string]string `json:"checks,omitempty"`
	References          []string          `json:"references,omitempty"`
	ReferencePartCounts []int             `json:"referencePartCounts,omitempty"`
}

// MarshalJSON writes the manifest with its data set's names as fields of their own.
func (m Manifest) MarshalJSON() ([]byte, error) {
	return json.Marshal(manifestJSON{
		Format: m.Format, Kind: m.Kind, Cluster: m.DataSet.Cluster, Namespace: m.DataSet.Namespace, DataSet: m.DataSet.Name,
		Run: m.Run, Tier: m.Tier, IntervalSeconds: m.IntervalSeconds, Started: m.Started, Finished: m.Finished,
		Program: m.Program, Engine: m.Engine, Recipients: m.Recipients, Payload: m.Payload, Checks: m.Checks,
		References: m.References, ReferencePartCounts: m.ReferencePartCounts,
	})
}

// UnmarshalJSON reads a manifest. A format newer than this build reads is read as far as it is understood; the caller
// warns (release.FormatAdvice) and goes on.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	var j manifestJSON
	if err := json.Unmarshal(data, &j); err != nil {
		return err
	}
	*m = Manifest{
		Format: j.Format, Kind: j.Kind, DataSet: DataSet{Cluster: j.Cluster, Namespace: j.Namespace, Name: j.DataSet},
		Run: j.Run, Tier: j.Tier, IntervalSeconds: j.IntervalSeconds, Started: j.Started, Finished: j.Finished,
		Program: j.Program, Engine: j.Engine, Recipients: j.Recipients, Payload: j.Payload, Checks: j.Checks,
		References: j.References, ReferencePartCounts: j.ReferencePartCounts,
	}
	return nil
}

// Validate refuses a manifest that does not describe a complete backup of its data set.
func (m *Manifest) Validate() error {
	if err := m.DataSet.Validate(); err != nil {
		return err
	}
	if _, err := RunTime(m.Run); err != nil {
		return err
	}
	if m.Kind == "" || len(m.Recipients) == 0 || len(m.Payload.Parts) == 0 {
		return errors.New("the manifest names no kind, recipients or parts")
	}
	if m.ReferencePartCounts != nil {
		if len(m.References) != len(m.ReferencePartCounts) {
			return errors.New("reference part counts must match the object IDs")
		}
		seen := make(map[string]bool, len(m.References))
		for i, n := range m.ReferencePartCounts {
			id := m.References[i]
			if n < 1 || n > 100000 || seen[id] || !IsObjectPartName(ObjectPartName(id, 0)) {
				return fmt.Errorf("invalid reference or part count at index %d", i)
			}
			seen[id] = true
		}
	}
	for i, p := range m.Payload.Parts {
		if p.Name != PartName(i) || p.SHA256 == "" {
			return fmt.Errorf("part %d is named %q or has no checksum", i, p.Name)
		}
	}
	return nil
}

// Backup is a complete backup found in a listing.
type Backup struct {
	DataSet  DataSet
	Run      string
	Time     time.Time // the run's start
	Dir      string    // the backup's directory, ending in /
	Size     int64     // of its parts and manifest
	Modified time.Time // when the manifest was stored
}

// Catalog reads a listing: the complete backups of every data set, oldest first. A run without a manifest is incomplete
// and left out, as are keys of any other shape.
func Catalog(objects []store.Object) map[DataSet][]Backup {
	sizes := map[string]int64{}
	for _, o := range objects {
		if i := strings.LastIndex(o.Key, "/data/"); i >= 0 {
			sizes[o.Key[:i+1]] += o.Size
		}
	}
	out := map[DataSet][]Backup{}
	for _, o := range objects {
		b, ok := parseManifestKey(o.Key)
		if !ok {
			continue
		}
		b.Size = sizes[b.Dir] + o.Size
		b.Modified = o.LastModified
		out[b.DataSet] = append(out[b.DataSet], b)
	}
	for k := range out {
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].Run < out[k][j].Run })
	}
	return out
}

// ParseRecordKey reads a record's key (RecordKey): its data set, type (drill or restore) and run; ok is false for every
// other key.
func ParseRecordKey(key string) (d DataSet, kind, run string, ok bool) {
	parts := strings.Split(key, "/")
	// cluster ns ds records type yyyy mm dd run.json
	if len(parts) != 9 || parts[3] != "records" || !typeRE.MatchString(parts[4]) || !strings.HasSuffix(parts[8], ".json") {
		return DataSet{}, "", "", false
	}
	d = DataSet{Cluster: parts[0], Namespace: parts[1], Name: parts[2]}
	run = strings.TrimSuffix(parts[8], ".json")
	t, err := RunTime(run)
	if err != nil || d.Validate() != nil || t.Format("2006/01/02") != strings.Join(parts[5:8], "/") {
		return DataSet{}, "", "", false
	}
	return d, parts[4], run, true
}

func parseManifestKey(key string) (Backup, bool) {
	parts := strings.Split(key, "/")
	// cluster ns ds backups yyyy mm dd run manifest.json
	if len(parts) != 9 || parts[3] != "backups" || parts[8] != ManifestName {
		return Backup{}, false
	}
	d := DataSet{Cluster: parts[0], Namespace: parts[1], Name: parts[2]}
	t, err := RunTime(parts[7])
	if err != nil || d.Validate() != nil || t.Format("2006/01/02") != strings.Join(parts[4:7], "/") {
		return Backup{}, false
	}
	return Backup{DataSet: d, Run: parts[7], Time: t, Dir: strings.Join(parts[:8], "/") + "/"}, true
}

// Newest is the newest backup at or before at (zero time: the newest of all).
func Newest(backups []Backup, at time.Time) (Backup, bool) {
	for i := len(backups) - 1; i >= 0; i-- {
		if at.IsZero() || !backups[i].Time.After(at) {
			return backups[i], true
		}
	}
	return Backup{}, false
}
