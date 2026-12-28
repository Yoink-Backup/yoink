package broker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A Restore into from another cluster's backups names a ClusterBackupImport (api.ImportSpec): the other cluster's
// repositories, a Secret with a reader credential for them and a Secret with the decryption keys of the mapped
// namespaces. The broker serves that Restore's fetch Jobs from the import exactly as it serves the cluster's own points:
// presigned reads of one point's objects and its namespace's key, signed with the import's credential, never its
// writer's; it refuses once the import has expired, for a pair it does not list, and once it is gone.

// Source is where a fetch reads its point: the cluster's own repositories (Import empty) or an import's, whose other
// cluster's data set (<namespace>/<name>) the Restore restores into To, this cluster's data set.
type Source struct {
	Import  string
	DataSet string
	To      string
}

// ImportPlace is an import as the broker reads with it: its spec, when it was created, its reader credential and
// each mapped namespace's decryption key (an age identity), by the other cluster's namespace.
type ImportPlace struct {
	Spec        api.ImportSpec
	Created     time.Time
	Credentials store.Credentials
	Identities  map[string]string
}

// ImportPlaces resolves a ClusterBackupImport by name.
type ImportPlaces interface {
	Place(ctx context.Context, name string) (ImportPlace, error)
}

// KubeImports reads ClusterBackupImports and their Secrets, of Namespace only, from the API server (the broker's
// ClusterRole: get clusterbackupimports; its Role in the platform's namespace: get secrets).
type KubeImports struct {
	Dyn       dynamic.Interface
	Core      kubernetes.Interface
	Namespace string
}

// Place resolves an import and its Secrets.
func (k KubeImports) Place(ctx context.Context, name string) (ImportPlace, error) {
	if k.Namespace == "" {
		return ImportPlace{}, errors.New("the broker serves no import (no --import-namespace)")
	}
	obj, err := k.Dyn.Resource(api.Imports).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return ImportPlace{}, err
	}
	spec, created, err := api.ImportOf(obj)
	if err != nil {
		return ImportPlace{}, err
	}
	secrets := k.Core.CoreV1().Secrets(k.Namespace)
	creds, err := secrets.Get(ctx, spec.CredentialsRef.Name, metav1.GetOptions{})
	if err != nil {
		return ImportPlace{}, fmt.Errorf("the import's credentials: %w", err)
	}
	keys, err := secrets.Get(ctx, spec.KeysRef.Name, metav1.GetOptions{})
	if err != nil {
		return ImportPlace{}, fmt.Errorf("the import's keys: %w", err)
	}
	place := ImportPlace{Spec: spec, Created: created, Identities: map[string]string{},
		Credentials: store.Credentials{AccessKey: strings.TrimSpace(string(creds.Data["access_key"])), SecretKey: strings.TrimSpace(string(creds.Data["secret_key"]))}}
	if place.Credentials.AccessKey == "" || place.Credentials.SecretKey == "" {
		return ImportPlace{}, errors.New("the import's credentials lack access_key or secret_key")
	}
	for ns, id := range keys.Data {
		place.Identities[ns] = strings.TrimSpace(string(id))
	}
	return place, nil
}

// importPlace resolves a usable import that lists the other cluster's data set from (with to, when given): created
// at most a day before it expires, not expired, and listing the pair.
func (s *Server) importPlace(ctx context.Context, name, from, to string) (ImportPlace, error) {
	if s.Imports == nil {
		return ImportPlace{}, refuse(http.StatusForbidden, "import", "the broker serves no import")
	}
	place, err := s.Imports.Place(ctx, name)
	if err != nil {
		return ImportPlace{}, refuse(http.StatusForbidden, "import", "the import %s: %v", name, err)
	}
	if err := place.Spec.Usable(place.Created, s.Now()); err != nil {
		reason := "import"
		if errors.Is(err, api.ErrImportExpired) {
			reason = "import-expired"
		}
		return ImportPlace{}, refuse(http.StatusForbidden, reason, "the import %s: %v", name, err)
	}
	if (to == "" && !place.Spec.ListsFrom(from)) || (to != "" && !place.Spec.Lists(from, to)) {
		return ImportPlace{}, refuse(http.StatusForbidden, "import", "the import %s does not list %s", name, from)
	}
	return place, nil
}

// importedPoint finds the point of the import's data set from in the first of its repositories that holds it, and
// returns that repository's backups and objects stores, opened with the import's credential.
func (s *Server) importedPoint(ctx context.Context, place ImportPlace, from, point string) (importedPoint, error) {
	ns, name, _ := strings.Cut(from, "/")
	d := repository.DataSet{Cluster: place.Spec.SourceCluster, Namespace: ns, Name: name}
	if err := d.Validate(); err != nil {
		return importedPoint{}, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	var last error = refuse(http.StatusNotFound, "no-backup", "%s has no point %s", d, point)
	for _, repo := range place.Spec.Repositories {
		c, err := s.openImport(repo, repo.Bucket, place.Credentials)
		if err != nil {
			return importedPoint{}, err
		}
		var references []repository.Reference
		b, data, m, err := s.findPoint(ctx, c, d, point, readCompact(&references))
		var ref *refusal
		if errors.As(err, &ref) && ref.status == http.StatusNotFound {
			continue
		}
		if err != nil {
			last = err
			continue
		}
		return importedPoint{dataSet: d, repo: repo, backups: c, backup: b, manifest: data, m: m, references: references}, nil
	}
	return importedPoint{}, last
}

type importedPoint struct {
	dataSet  repository.DataSet
	repo     api.ImportRepository
	backups  store.Store
	backup   repository.Backup
	manifest []byte
	m        *repository.Manifest // without its References
	// the manifest's references, compact
	references []repository.Reference
}

// openImport opens a bucket of an import's repository with its credential: OpenImport, or the S3 endpoint the import
// names, signed for the region of <region>/<bucket>.
func (s *Server) openImport(repo api.ImportRepository, bucket string, key store.Credentials) (store.Store, error) {
	if s.OpenImport == nil {
		return nil, errors.New("the broker opens no import's repository")
	}
	return s.OpenImport(repo, bucket, key)
}

// importIdentity is the decryption key of the other cluster's namespace that the import holds.
func importIdentity(place ImportPlace, namespace string) (string, error) {
	id := place.Identities[namespace]
	if id == "" {
		return "", refuse(http.StatusForbidden, "import", "the import holds no key of namespace %s", namespace)
	}
	return id, nil
}

// readImported grants the reads of an imported point's parts and hands over its namespace's key from the import.
func (s *Server) readImported(ctx context.Context, src Source, point string) (ReadAnswer, error) {
	place, err := s.importPlace(ctx, src.Import, src.DataSet, src.To)
	if err != nil {
		return ReadAnswer{}, err
	}
	p, err := s.importedPoint(ctx, place, src.DataSet, point)
	if err != nil {
		return ReadAnswer{}, err
	}
	id, err := importIdentity(place, p.dataSet.Namespace)
	if err != nil {
		return ReadAnswer{}, err
	}
	answer := ReadAnswer{Run: p.backup.Run, PointManifest: p.manifest, Parts: map[string]store.Grant{}, Identity: id}
	for _, part := range p.m.Payload.Parts {
		g, err := p.backups.GrantGet(p.backup.Dir+part.Name, "", s.Config.ReadFor)
		if err != nil {
			return ReadAnswer{}, err
		}
		answer.Parts[part.Name] = g
	}
	s.Log.Info("read", "import", src.Import, "dataSet", p.dataSet.String(), "run", p.backup.Run, "parts", len(answer.Parts))
	return answer, nil
}
