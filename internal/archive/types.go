package archive

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/conversion"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/Yoink-Backup/yoink/internal/api"
)

// The archive API's group, its version and the StepLog resource. The group is the one name below the platform's API
// group that a binary holds (scripts/check_public_binary.py).
const (
	Group           = "archive." + api.Domain
	Version         = "v1alpha1"
	StepLogResource = "steplogs"
)

// GroupVersion is the archive API's served version.
var GroupVersion = schema.GroupVersion{Group: Group, Version: Version}

// StepLogs is the StepLog resource, for clients.
var StepLogs = GroupVersion.WithResource(StepLogResource)

// MaxLog is the most of one container's log a StepLog keeps, in bytes: its first and its last half, the cut marked
// between them.
const MaxLog = 1 << 20

// MaxRequestBytes bounds an archive API request and a stored StepLog metadata record.
// It leaves room for JSON escaping in a request carrying MaxLog bytes of text.
const MaxRequestBytes = 8 * MaxLog

// The labels of a StepLog, under the platform's API group: the run (its UID), the step and the attempt (the Pod).
var (
	LabelRun     = api.Key("run")
	LabelStep    = api.Key("step")
	LabelAttempt = api.Key("attempt")
)

// StepLog is the kept log of one attempt of a run's step, or of one service of a Restore's target. Log is the
// container's error output as kept: at most MaxLog bytes, with invalid UTF-8 replaced; a list leaves it out. It is kept
// as long as its run: the coordinator deletes a run's StepLogs (by LabelRun) when it prunes the run, and the log
// bucket's lifecycle expires whatever is left after the run archive's two years.
// +k8s:openapi-gen=true
type StepLog struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              StepLogSpec `json:"spec"`
	Log               string      `json:"log,omitempty"`
}

// StepLogSpec says whose log it is and how much of it was kept.
// +k8s:openapi-gen=true
type StepLogSpec struct {
	// Run is the Backup or Restore the step belongs to.
	Run RunReference `json:"run"`
	// Step is the run's step (capture-1, target, verify-2); Pod, Node and Container the attempt that wrote the log.
	Step      string `json:"step"`
	Pod       string `json:"pod"`
	Node      string `json:"node,omitempty"`
	Container string `json:"container"`
	// Bytes is how much of the log was kept; Original how much the container wrote, more when the middle was cut.
	Bytes    int64 `json:"bytes"`
	Original int64 `json:"original"`
}

// RunReference names a run: its kind (Backup or Restore), name and UID.
// +k8s:openapi-gen=true
type RunReference struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// StepLogList is a list of StepLogs, without their logs.
// +k8s:openapi-gen=true
type StepLogList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StepLog `json:"items"`
}

// DeepCopyObject copies the StepLog.
func (s *StepLog) DeepCopyObject() runtime.Object { return s.DeepCopy() }

// DeepCopy copies the StepLog.
func (s *StepLog) DeepCopy() *StepLog {
	if s == nil {
		return nil
	}
	out := *s
	s.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	return &out
}

// DeepCopyObject copies the list.
func (l *StepLogList) DeepCopyObject() runtime.Object { return l.DeepCopy() }

// DeepCopy copies the list.
func (l *StepLogList) DeepCopy() *StepLogList {
	if l == nil {
		return nil
	}
	out := *l
	l.ListMeta.DeepCopyInto(&out.ListMeta)
	out.Items = make([]StepLog, len(l.Items))
	for i := range l.Items {
		out.Items[i] = *l.Items[i].DeepCopy()
	}
	return &out
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Name is a StepLog's name: <run uid>.<step>.<pod>, which also places it in the bucket.
func Name(runUID, step, pod string) string { return runUID + "." + step + "." + pod }

// ParseName reads a StepLog's name into its run UID, step and Pod.
func ParseName(name string) (runUID, step, pod string, err error) {
	parts := strings.Split(name, ".")
	if len(parts) != 3 || len(name) > 253 {
		return "", "", "", fmt.Errorf("a step log's name is <run uid>.<step>.<pod>, not %q", name)
	}
	for _, p := range parts {
		if !nameRE.MatchString(p) {
			return "", "", "", fmt.Errorf("a step log's name is <run uid>.<step>.<pod>, not %q", name)
		}
	}
	return parts[0], parts[1], parts[2], nil
}

// AddToScheme registers the archive API's kinds, served in Version and handled in the internal version, which is the
// same Go type: the API has one version, so no conversion changes anything.
func AddToScheme(scheme *runtime.Scheme) error {
	internal := schema.GroupVersion{Group: Group, Version: runtime.APIVersionInternal}
	kinds := []runtime.Object{&StepLog{}, &StepLogList{}, &RecoveryPoint{}, &RecoveryPointList{}}
	scheme.AddKnownTypes(GroupVersion, kinds...)
	scheme.AddKnownTypes(internal, kinds...)
	metav1.AddToGroupVersion(scheme, GroupVersion)
	// a download's query (download.go), which a connect request's parameter codec reads into its options
	scheme.AddKnownTypes(GroupVersion, &PointDownloadOptions{})
	scheme.AddKnownTypes(internal, &PointDownloadOptions{})
	if err := scheme.AddConversionFunc((*url.Values)(nil), (*PointDownloadOptions)(nil), func(a, b any, s conversion.Scope) error {
		return pointDownloadFromQuery(a.(*url.Values), b.(*PointDownloadOptions), s)
	}); err != nil {
		return err
	}
	for _, add := range []func(*runtime.Scheme) error{
		same((*StepLog).DeepCopy), same((*StepLogList).DeepCopy), same((*RecoveryPoint).DeepCopy), same((*RecoveryPointList).DeepCopy),
		same(func(o *PointDownloadOptions) *PointDownloadOptions { return o.DeepCopyObject().(*PointDownloadOptions) }),
	} {
		if err := add(scheme); err != nil {
			return err
		}
	}
	return nil
}

// same registers the conversion of a kind to itself, a copy.
func same[T any](deepCopy func(*T) *T) func(*runtime.Scheme) error {
	return func(scheme *runtime.Scheme) error {
		return scheme.AddConversionFunc((*T)(nil), (*T)(nil), func(in, out any, _ conversion.Scope) error {
			*out.(*T) = *deepCopy(in.(*T))
			return nil
		})
	}
}
