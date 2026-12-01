package archive

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// The RecoveryPoint resource, for clients.
const RecoveryPointResource = "recoverypoints"

// RecoveryPoints is the RecoveryPoint resource, for clients.
var RecoveryPoints = GroupVersion.WithResource(RecoveryPointResource)

// The labels the server gives a RecoveryPoint, for label selectors: its data set's name and the manifest's kind, under
// the keys the platform's other objects carry them.
var (
	LabelDataSet = api.Key(api.NameDataSet)
	LabelKind    = api.Key(api.NameKind)
)

// RecoveryPoint is one backup run's point as the cluster's repositories hold it, read from its manifest, its clear
// catalog and file list and each repository's listing; it is never stored anywhere else and never changes through the
// API. Files is the point's file list, which only a get carries.
// +k8s:openapi-gen=true
type RecoveryPoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RecoveryPointSpec `json:"spec"`
	Files             []PointFile       `json:"files,omitempty"`
}

// RecoveryPointSpec says what the point is, whose it is and where its copies lie.
// +k8s:openapi-gen=true
type RecoveryPointSpec struct {
	// DataSet is the data set the point belongs to, and whether a DataSet of that name exists in the namespace now.
	DataSet PointDataSet `json:"dataSet"`
	// Registration is the DataSet and subject the point was captured for, from its catalog; a point without a catalog
	// (not procedure-bound) has none.
	Registration *PointRegistration `json:"registration,omitempty"`
	// ID is the point's ID, its manifest's SHA-256 (sha256:<hex>), which a Restore's recoveryPointRef names; empty when
	// no copy's manifest could be read.
	ID string `json:"id,omitempty"`
	// Run is the repository run (yyyymmddthhmmssz); Started and Finished when the backup ran.
	Run      string       `json:"run"`
	Started  *metav1.Time `json:"started,omitempty"`
	Finished *metav1.Time `json:"finished,omitempty"`
	// Kind is the data set's kind the manifest records (postgres, procedure, …), Tier its tier, Program the yoink
	// version that wrote it and Engine the source's engine and the tool that read it.
	Kind    string            `json:"kind,omitempty"`
	Tier    string            `json:"tier,omitempty"`
	Program string            `json:"program,omitempty"`
	Engine  map[string]string `json:"engine,omitempty"`
	// Size and Digest are the payload's plaintext size and SHA-256 (sha256:<hex>): a procedure point's index archive
	// (its catalog, indexes and evidence), not its data.
	Size   int64  `json:"size"`
	Digest string `json:"digest,omitempty"`
	// DataBytes are a procedure point's data bytes as captured: its files' (in the chunks it references) and its object
	// sets' objects', the ones it reuses from earlier points included; 0 for a point that records none.
	DataBytes int64 `json:"dataBytes,omitempty"`
	// LogicalBytes are the bytes the point captured, before compression and encryption: its payload's plaintext and
	// the data bytes its payload only names (Size and DataBytes). It is what a restore of the point writes.
	LogicalBytes int64 `json:"logicalBytes,omitempty"`
	// StoredBytes are the bytes the repositories hold for the point, summed over its copies that have a size: each
	// copy's own objects and every object it references, compressed and encrypted. Points of one data set share
	// referenced objects, so the points' stored bytes add up to more than their data set holds.
	StoredBytes int64 `json:"storedBytes,omitempty"`
	// MadeBy is the run that made the point, where the manifest records it: the Backup of a procedure point.
	MadeBy *PointMaker `json:"madeBy,omitempty"`
	// Copies are the point's copies, one per repository whose listing holds its manifest.
	Copies []PointCopy `json:"copies"`
}

// PointDataSet names the point's data set. Exists says whether a DataSet of that name exists in the namespace now, and
// UID is that DataSet's UID, which differs from the registration's when the DataSet was made again.
// +k8s:openapi-gen=true
type PointDataSet struct {
	Name   string `json:"name"`
	Exists bool   `json:"exists"`
	UID    string `json:"uid,omitempty"`
}

// PointRegistration is the DataSet and subject a point was captured for, as its frozen catalog records them.
// +k8s:openapi-gen=true
type PointRegistration struct {
	DataSetUID string       `json:"dataSetUID"`
	Subject    PointSubject `json:"subject"`
}

// PointSubject is the object a procedure-bound DataSet protects.
// +k8s:openapi-gen=true
type PointSubject struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// PointMaker names the run that made a point: its kind and name.
// +k8s:openapi-gen=true
type PointMaker struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// PointCopy is one copy of a point: the site and bucket of its store, its state there (repository.CopyVisible,
// CopyMissingParts or CopyUnverified), until when the manifest is locked, absent when its lock could not be read, and
// what the site holds for it, absent when that could not be measured: its manifest could not be read, or it
// references objects and the site's objects repository is not listed.
// +k8s:openapi-gen=true
type PointCopy struct {
	Site        string         `json:"site"`
	Bucket      string         `json:"bucket"`
	State       string         `json:"state"`
	LockedUntil *metav1.Time   `json:"lockedUntil,omitempty"`
	Size        *PointCopySize `json:"size,omitempty"`
}

// PointCopySize is what a site holds for one copy of a point, in bytes as stored (compressed and encrypted).
// +k8s:openapi-gen=true
type PointCopySize struct {
	// StoredBytes is everything the copy needs at the site: OwnBytes and ReferencedBytes.
	StoredBytes int64 `json:"storedBytes"`
	// OwnBytes are the copy's own objects in the points repository (its parts, manifest, catalog and file list), which
	// no other point shares.
	OwnBytes int64 `json:"ownBytes"`
	// ReferencedBytes are the objects the point references in the site's objects repository (chunks and object set
	// objects), each counted in full, also where other points of the data set reference it too.
	ReferencedBytes int64 `json:"referencedBytes"`
	// UniqueBytes is OwnBytes plus the referenced objects that no other point of the data set at the site references:
	// what the site holds for this point alone. Absent while a manifest of the data set there cannot be read.
	UniqueBytes *int64 `json:"uniqueBytes,omitempty"`
}

// PointFile is one file of a point as its file list records it: its path, length and SHA-256 (sha256:<hex>).
// +k8s:openapi-gen=true
type PointFile struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// RecoveryPointList is a list of RecoveryPoints, without their files.
// +k8s:openapi-gen=true
type RecoveryPointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RecoveryPoint `json:"items"`
}

// PointName is a RecoveryPoint's name: <data set>.<run>.
func PointName(dataSet, run string) string { return dataSet + "." + run }

// ParsePointName reads a RecoveryPoint's name into its data set and run. The run has a fixed shape without dots, so
// the name is cut at its last dot: a data set's name may hold dots.
func ParsePointName(name string) (dataSet, run string, err error) {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return "", "", fmt.Errorf("a recovery point's name is <data set>.<run>, not %q", name)
	}
	dataSet, run = name[:i], name[i+1:]
	if _, err := repository.RunTime(run); err != nil {
		return "", "", fmt.Errorf("a recovery point's name is <data set>.<run>, not %q", name)
	}
	if err := (repository.DataSet{Cluster: "c", Namespace: "n", Name: dataSet}).Validate(); err != nil {
		return "", "", fmt.Errorf("a recovery point's name is <data set>.<run>, not %q", name)
	}
	return dataSet, run, nil
}

// DeepCopyObject copies the RecoveryPoint.
func (p *RecoveryPoint) DeepCopyObject() runtime.Object { return p.DeepCopy() }

// DeepCopy copies the RecoveryPoint.
func (p *RecoveryPoint) DeepCopy() *RecoveryPoint {
	if p == nil {
		return nil
	}
	out := *p
	p.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	s := &out.Spec
	if p.Spec.Registration != nil {
		r := *p.Spec.Registration
		s.Registration = &r
	}
	s.Started, s.Finished = p.Spec.Started.DeepCopy(), p.Spec.Finished.DeepCopy()
	if p.Spec.Engine != nil {
		s.Engine = make(map[string]string, len(p.Spec.Engine))
		for k, v := range p.Spec.Engine {
			s.Engine[k] = v
		}
	}
	if p.Spec.MadeBy != nil {
		m := *p.Spec.MadeBy
		s.MadeBy = &m
	}
	if p.Spec.Copies != nil {
		s.Copies = make([]PointCopy, len(p.Spec.Copies))
		for i, c := range p.Spec.Copies {
			c.LockedUntil = c.LockedUntil.DeepCopy()
			if c.Size != nil {
				size := *c.Size
				if size.UniqueBytes != nil {
					unique := *size.UniqueBytes
					size.UniqueBytes = &unique
				}
				c.Size = &size
			}
			s.Copies[i] = c
		}
	}
	if p.Files != nil {
		out.Files = append([]PointFile(nil), p.Files...)
	}
	return &out
}

// DeepCopyObject copies the list.
func (l *RecoveryPointList) DeepCopyObject() runtime.Object { return l.DeepCopy() }

// DeepCopy copies the list.
func (l *RecoveryPointList) DeepCopy() *RecoveryPointList {
	if l == nil {
		return nil
	}
	out := *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	if l.Items != nil {
		out.Items = make([]RecoveryPoint, len(l.Items))
		for i := range l.Items {
			out.Items[i] = *l.Items[i].DeepCopy()
		}
	}
	return &out
}
