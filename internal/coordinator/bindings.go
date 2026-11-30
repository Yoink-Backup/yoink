// Package coordinator runs registered procedures inside a cluster: it resolves the admin-owned bindings of a frozen
// step, builds the step's suspended Job and its job-owned credential, and releases the Job through the dispatcher.
package coordinator

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/failure"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Grant is the spec of a ClusterBackupGrant: per subject kind, what of the DataSet's namespace a procedure binding that
// names it with grantRef gives its step: keys of a Secret, groups of files from named Secrets and ConfigMaps, a token of
// the step's own account for one audience, and a frozen copy of one of the subject's claims.
type Grant struct {
	Subjects []GrantSubject `json:"subjects"`
}

// GrantSubject is one subject kind's rule of a Grant.
type GrantSubject struct {
	APIVersion string                       `json:"apiVersion"`
	Kind       string                       `json:"kind"`
	Secret     *SecretSelector              `json:"secret"`
	Keys       []string                     `json:"keys"`
	Files      map[string][]GrantFileSource `json:"files"`
	Token      *TokenGrant                  `json:"serviceAccountToken"`
	APIToken   *APITokenGrant               `json:"apiServerToken"`
	Volume     *VolumeGrant                 `json:"volumeSnapshot"`
}

// APITokenGrant is a short-lived token of the subject, a ServiceAccount of the DataSet's namespace, for the API server
// itself: the one grant with which a step signs in to the cluster. The coordinator requests it per step, bound to a
// Secret its Job owns and expiring with the step's deadline, at most after ExpirationSeconds, and only when the
// ServiceAccount names the grant in its annotation APITokenAnnotation.
type APITokenGrant struct {
	ExpirationSeconds int64 `json:"expirationSeconds,omitempty"`
}

// The keys of a granted API server token in the step's binding: the token and the cluster's CA certificate.
const (
	APITokenKey = "token"
	APICAKey    = "ca.crt"
)

// APITokenAnnotation is the annotation of a ServiceAccount that consents to the grant it names giving steps its tokens.
var APITokenAnnotation = api.Key("api-server-token")

// SecretSelector names a Secret by a string field of the subject plus an optional suffix.
type SecretSelector struct {
	NameFrom string `json:"nameFrom"`
	Suffix   string `json:"suffix,omitempty"`
}

// GrantFileSource is one Secret or ConfigMap of the DataSet's namespace and the keys of it a file group holds, each at a
// relative path.
type GrantFileSource struct {
	Secret    string          `json:"secret,omitempty"`
	ConfigMap string          `json:"configMap,omitempty"`
	Items     []GrantFileItem `json:"items"`
}

// GrantFileItem is one key of a file source and its file: a relative path and an optional mode, readable and never writable.
type GrantFileItem struct {
	Key  string `json:"key"`
	Path string `json:"path"`
	Mode *int32 `json:"mode,omitempty"`
}

// TokenGrant is a projected token of the step's own account for one audience, which a store's own authentication
// reviews; never the API server's.
type TokenGrant struct {
	Audience          string `json:"audience"`
	ExpirationSeconds int64  `json:"expirationSeconds,omitempty"`
}

// VolumeGrant is a frozen copy of a claim of the subject: Prefix + the subject's field Claim.NameFrom + Suffix, taken as
// a VolumeSnapshot of SnapshotClassName.
type VolumeGrant struct {
	Claim struct {
		NameFrom string `json:"nameFrom"`
		Prefix   string `json:"prefix,omitempty"`
		Suffix   string `json:"suffix,omitempty"`
	} `json:"claim"`
	SnapshotClassName string `json:"snapshotClassName"`
}

// Granted is what a grant resolves to for one subject in the DataSet's namespace.
type Granted struct {
	Namespace string
	// Secret and Keys are the Secret whose keys the step receives (none when the grant names no Secret).
	Secret string
	Keys   []string
	Files  map[string][]GrantFileSource
	Token  *TokenGrant
	// APIToken is a token of the subject for the API server (an apiServerToken grant).
	APIToken *APITokenGrant
	// Claim is the subject's claim the step gets a frozen copy of, from a VolumeSnapshot of SnapshotClass.
	Claim, SnapshotClass string
}

var fieldPath = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(\.[A-Za-z][A-Za-z0-9]*)*$`)

// fileGroup is a file group's name: a directory of its own under the binding's.
var fileGroup = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Resolve resolves what the grant gives a step for the subject. Everything is in the DataSet's namespace: a grant never
// reaches into another namespace, also for a cluster-scoped subject.
func (g Grant) Resolve(namespace string, subject *unstructured.Unstructured) (Granted, error) {
	i := slices.IndexFunc(g.Subjects, func(s GrantSubject) bool {
		return s.APIVersion == subject.GetAPIVersion() && s.Kind == subject.GetKind()
	})
	if i < 0 {
		return Granted{}, fmt.Errorf("grant has no rule for %s %s", subject.GetAPIVersion(), subject.GetKind())
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 {
		return Granted{}, errors.New("grant needs the DataSet's namespace")
	}
	rule := g.Subjects[i]
	out := Granted{Namespace: namespace}
	if rule.Secret == nil && rule.Files == nil && rule.Token == nil && rule.APIToken == nil && rule.Volume == nil {
		return Granted{}, errors.New("grant rule gives nothing")
	}
	if (rule.Secret != nil) != (len(rule.Keys) > 0) {
		return Granted{}, errors.New("a granted Secret names its keys, and keys belong to a granted Secret")
	}
	if rule.Secret != nil {
		name, err := subjectName(subject, rule.Secret.NameFrom, "", rule.Secret.Suffix)
		if err != nil {
			return Granted{}, err
		}
		for _, k := range rule.Keys {
			if len(validation.IsConfigMapKey(k)) != 0 {
				return Granted{}, fmt.Errorf("invalid grant key %q", k)
			}
		}
		out.Secret, out.Keys = name, slices.Clone(rule.Keys)
	}
	if len(rule.Files) > 8 {
		return Granted{}, errors.New("a grant gives at most 8 file groups")
	}
	for group, sources := range rule.Files {
		if !fileGroup.MatchString(group) || len(sources) == 0 {
			return Granted{}, fmt.Errorf("invalid file group %q", group)
		}
		paths := map[string]bool{}
		for _, src := range sources {
			if (src.Secret == "") == (src.ConfigMap == "") || len(validation.IsDNS1123Subdomain(src.Secret+src.ConfigMap)) != 0 || len(src.Items) == 0 {
				return Granted{}, fmt.Errorf("file group %s: a source is one Secret or one ConfigMap with its items", group)
			}
			for _, item := range src.Items {
				if len(validation.IsConfigMapKey(item.Key)) != 0 || !relativeFile(item.Path) || paths[item.Path] ||
					item.Mode != nil && (*item.Mode < 0o400 || *item.Mode > 0o555 || *item.Mode&0o222 != 0) {
					return Granted{}, fmt.Errorf("file group %s: invalid item %s at %q", group, item.Key, item.Path)
				}
				paths[item.Path] = true
			}
		}
	}
	out.Files = rule.Files
	if t := rule.Token; t != nil {
		if t.Audience == "" || t.ExpirationSeconds != 0 && (t.ExpirationSeconds < 600 || t.ExpirationSeconds > 3600) {
			return Granted{}, errors.New("a granted token names its audience and expires within 10 to 60 minutes")
		}
		out.Token = &TokenGrant{Audience: t.Audience, ExpirationSeconds: cmp.Or(t.ExpirationSeconds, 600)}
	}
	if t := rule.APIToken; t != nil {
		if subject.GetAPIVersion() != "v1" || subject.GetKind() != "ServiceAccount" {
			return Granted{}, errors.New("an API server token is granted for a ServiceAccount alone")
		}
		if t.ExpirationSeconds != 0 && (t.ExpirationSeconds < 600 || t.ExpirationSeconds > 3600) {
			return Granted{}, errors.New("a granted API server token expires within 10 to 60 minutes")
		}
		if slices.Contains(out.Keys, APITokenKey) || slices.Contains(out.Keys, APICAKey) {
			return Granted{}, fmt.Errorf("a grant of an API server token gives no Secret key %s or %s of its own", APITokenKey, APICAKey)
		}
		out.APIToken = &APITokenGrant{ExpirationSeconds: cmp.Or(t.ExpirationSeconds, 3600)}
	}
	if v := rule.Volume; v != nil {
		claim, err := subjectName(subject, v.Claim.NameFrom, v.Claim.Prefix, v.Claim.Suffix)
		if err != nil {
			return Granted{}, err
		}
		if len(validation.IsDNS1123Subdomain(v.SnapshotClassName)) != 0 {
			return Granted{}, errors.New("a granted volume names its snapshot class")
		}
		out.Claim, out.SnapshotClass = claim, v.SnapshotClassName
	}
	return out, nil
}

// AllKeys are the keys the step's binding holds: the granted Secret's and, with an API server token, its token and CA
// certificate.
func (g Granted) AllKeys() []string {
	keys := slices.Clone(g.Keys)
	if g.APIToken != nil {
		keys = append(keys, APICAKey, APITokenKey)
	}
	slices.Sort(keys)
	return keys
}

// subjectName is prefix + the subject's string field + suffix, an object name.
func subjectName(subject *unstructured.Unstructured, field, prefix, suffix string) (string, error) {
	if !fieldPath.MatchString(field) {
		return "", fmt.Errorf("invalid field path %q", field)
	}
	base, found, err := unstructured.NestedString(subject.Object, strings.Split(field, ".")...)
	if err != nil || !found || base == "" {
		return "", fmt.Errorf("subject has no string field %s", field)
	}
	name := prefix + base + suffix
	if len(validation.IsDNS1123Subdomain(name)) != 0 {
		return "", fmt.Errorf("grant resolves to invalid name %q", name)
	}
	return name, nil
}

// relativeFile is a relative path of a file: no empty, . or .. segment.
func relativeFile(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || len(p) > 512 {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || len(validation.IsConfigMapKey(seg)) != 0 {
			return false
		}
	}
	return true
}

// Format is the spec of a ClusterBindingFormat: environment variables of a step and the granted key each one reads,
// and where the granted files, token and volume appear. Every granted key is also a file of the binding's directory.
type Format struct {
	Env        map[string]string `json:"env"`
	FilePaths  map[string]string `json:"filePaths"`
	TokenPath  string            `json:"tokenPath"`
	VolumePath string            `json:"volumePath"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedPaths are the step runner's own directories, where no binding appears but its keys under /bindings.
var reservedPaths = []string{"/point", "/work", "/tmp", "/tools", "/yoink", api.JobDir, bindingsPath}

// Check verifies that the format reads only what the grant gives, sets no variable the step runner owns and places
// nothing in the step runner's directories.
func (f Format) Check(granted Granted) error {
	for name, key := range f.Env {
		if !envName.MatchString(name) || name == "PATH" || strings.HasPrefix(name, "YOINK_") {
			return fmt.Errorf("binding format may not set %q", name)
		}
		if !slices.Contains(granted.AllKeys(), key) {
			return fmt.Errorf("binding format reads key %q that the grant does not provide", key)
		}
	}
	for group, dir := range f.FilePaths {
		if _, ok := granted.Files[group]; !ok {
			return fmt.Errorf("binding format places file group %q that the grant does not provide", group)
		}
		if err := mountPath(dir); err != nil {
			return err
		}
	}
	if f.TokenPath != "" && (granted.Token == nil || mountPath(f.TokenPath) != nil) {
		return errors.New("binding format places a token the grant does not provide, or at an invalid path")
	}
	if f.VolumePath != "" && (granted.Claim == "" || mountPath(f.VolumePath) != nil) {
		return errors.New("binding format places a volume the grant does not provide, or at an invalid path")
	}
	return nil
}

// mountPath is an absolute, clean directory outside the step runner's directories.
func mountPath(p string) error {
	if !strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "/" {
		return fmt.Errorf("binding path %q is no absolute directory", p)
	}
	for _, r := range reservedPaths {
		if p == r || strings.HasPrefix(p, r+"/") {
			return fmt.Errorf("binding path %q is the step runner's", p)
		}
	}
	return nil
}

// fileKey is a secret file item's key in the step's job-owned Secret, apart from the granted keys.
func fileKey(group string, source int, key string) string {
	return fmt.Sprintf("files.%s.%d.%s", group, source, key)
}

// GrantIdentity ties a step's credential to its Job, frozen step and binding source, as the dispatcher checks it.
type GrantIdentity struct {
	Name, JobName       string
	JobUID              types.UID
	StepDigest          string
	SourceUID           types.UID
	GrantRef, ConfigRef string
}

// GrantSecret is the step's job-owned copy of exactly what it is granted from Secrets: the granted keys, and each
// secret file item under its fileKey. The Job never mounts a source itself, so the approval pins one exact credential
// version and the grant ends with the Job.
func GrantSecret(namespace string, data map[string][]byte, id GrantIdentity) *core.Secret {
	yes, controller := true, true
	return &core.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: id.Name,
			Annotations: map[string]string{
				api.Key("step-digest"): id.StepDigest, api.Key("grant-source-uid"): string(id.SourceUID),
				api.Key("grant-ref"): id.GrantRef, api.Key("grant-config-ref"): id.ConfigRef,
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: id.JobName, UID: id.JobUID, Controller: &controller}},
		},
		Immutable: &yes,
		Type:      core.SecretTypeOpaque,
		Data:      data,
	}
}

// readOnce remembers read's first answer for each name.
func readOnce[V any](read func(string) (V, error)) func(string) (V, error) {
	type answer struct {
		value V
		err   error
	}
	seen := map[string]answer{}
	return func(name string) (V, error) {
		if a, ok := seen[name]; ok {
			return a.value, a.err
		}
		v, err := read(name)
		seen[name] = answer{v, err}
		return v, err
	}
}

// grantedData collects what a step is granted from the namespace's Secrets (secret) and ConfigMaps (config): the
// granted keys and every file item under its fileKey. A nil reader leaves its side out, so a copy is built from its own
// sources alone. A missing object or key fails as InputMissing: whatever writes it, such as the provisioner of a store
// that is not ready yet, may not have written it so far, which says nothing of the declaration.
func grantedData(granted Granted, secret func(string) (map[string][]byte, error), config func(string) (map[string]string, error)) (map[string][]byte, map[string]string, error) {
	secrets, configs := map[string][]byte{}, map[string]string{}
	// each source object is read once, so every key and item of it comes from one version of it
	if secret != nil {
		secret = readOnce(secret)
	}
	if config != nil {
		config = readOnce(config)
	}
	if granted.Secret != "" && secret != nil {
		data, err := secret(granted.Secret)
		if err != nil {
			return nil, nil, missing(fmt.Errorf("granted Secret %s: %w", granted.Secret, err))
		}
		for _, k := range granted.Keys {
			v, ok := data[k]
			if !ok {
				return nil, nil, missing(fmt.Errorf("secret %s/%s lacks granted key %q", granted.Namespace, granted.Secret, k))
			}
			secrets[k] = v
		}
	}
	for _, group := range slices.Sorted(maps.Keys(granted.Files)) {
		for i, src := range granted.Files[group] {
			if (src.Secret != "" && secret == nil) || (src.ConfigMap != "" && config == nil) {
				continue
			}
			for _, item := range src.Items {
				if src.Secret != "" {
					data, err := secret(src.Secret)
					if err != nil {
						return nil, nil, missing(fmt.Errorf("file group %s: Secret %s: %w", group, src.Secret, err))
					}
					v, ok := data[item.Key]
					if !ok {
						return nil, nil, missing(fmt.Errorf("file group %s: Secret %s lacks %q", group, src.Secret, item.Key))
					}
					secrets[fileKey(group, i, item.Key)] = v
					continue
				}
				data, err := config(src.ConfigMap)
				if err != nil {
					return nil, nil, missing(fmt.Errorf("file group %s: ConfigMap %s: %w", group, src.ConfigMap, err))
				}
				v, ok := data[item.Key]
				if !ok {
					return nil, nil, missing(fmt.Errorf("file group %s: ConfigMap %s lacks %q", group, src.ConfigMap, item.Key))
				}
				configs[fileKey(group, i, item.Key)] = v
			}
		}
	}
	return secrets, configs, nil
}

// missing classes a granted object that does not exist, or a granted key its object does not hold, as InputMissing;
// any other failure to read the object, or a read that got no answer, stays as it is.
func missing(err error) error {
	var status apierrors.APIStatus
	if (errors.As(err, &status) && !apierrors.IsNotFound(err)) || unanswered(err) {
		return err
	}
	return failure.Classed(failure.InputMissing, err)
}
