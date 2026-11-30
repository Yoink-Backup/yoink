// Package broker is the backup platform's broker: the one holder of a cluster's writer key, which hands the
// coordinator's seal and fetch Jobs short-lived presigned requests for their own namespace's place in the cluster's
// repository, so that no step holds a provider key.
//
// A Job proves its namespace with its projected ServiceAccount token (audience backup-broker), which the broker checks
// with the API server (TokenReview): only the ServiceAccounts yoink-seal and yoink-fetch count, and the namespace comes
// from the token, never from the request. A seal writes only for a Backup of its namespace that finished its capture, a
// fetch reads only the point an open Restore of its namespace asks for. Every upload grant names one key under
// <cluster>/<namespace>/<data set>/ of the in-region repository and signs x-amz-checksum-sha256 (so the body must be the
// one the Job hashed) and If-None-Match: * (so it never replaces an object), and never Content-MD5, which some providers
// do not check. The broker signs nothing for the second region: the copier writes that copy with an identity of its own.
// For a read the broker presigns reads of the point's parts and derives the namespace's key from the cluster's restore
// master.
package broker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// SealWorker is the per-namespace account of the coordinator's seal Jobs, which write procedure points.
const SealWorker = "yoink-seal"

type sealWorkerContextKey struct{}

// SealableRuns resolves the procedure-bound DataSet a seal Job writes for. A non-empty backup names the Backup that
// must have finished its capture; an empty one accepts any such Backup of the DataSet (for the run's uploads).
type SealableRuns interface {
	Sealable(ctx context.Context, namespace, dataSet, backup string) error
}

// Config is the broker's configuration.
type Config struct {
	Cluster      string
	Region       string        // the in-region repository's region
	Site         string        // the capture site, whose directory of KeyDir holds the writer's key
	BackupBucket string        // the backups' repository
	ObjectBucket string        // the objects repository: the stored objects that runs reference (class r60)
	RecordBucket string        // the records' repository
	Escrow       []string      // the trust zone's escrow recipients (age1…)
	KeyDir       string        // the writer's keys: Site's directory with the files access_key and secret_key, read at each request
	MasterFile   string        // the cluster's restore master: its bytes, at least 32
	UploadFor    time.Duration // how long an upload grant lasts
	ReadFor      time.Duration // how long a read grant lasts
	PartSize     int
	Coordinator  string // the coordinator's ServiceAccount, <namespace>/<name>: the one reader of points' catalogs
	Copier       string // the copier's ServiceAccount, <namespace>/<name>: the one reader of namespaces' recipients
	// Drill is the archive buckets' drill's ServiceAccount, <namespace>/<name>, and DrillDataSets the data sets
	// (<namespace>/<name>) whose key and record it gets
	Drill         string
	DrillDataSets []string
}

// Reviewer authenticates a worker's token: its namespace and ServiceAccount.
type Reviewer interface {
	Review(ctx context.Context, token string) (namespace, serviceAccount string, err error)
}

// Server serves the broker's API.
type Server struct {
	Config   Config
	Reviewer Reviewer
	Now      func() time.Time
	// Open opens a bucket of the region's object storage with the writer's key; tests point it at the stand-in.
	Open func(bucket string, key store.Credentials) (store.Store, error)
	// Sealable finds the captured procedure runs the seal account may write.
	Sealable SealableRuns
	// Fetchable finds the procedure points an open Restore asks for, which the fetch account may read.
	Fetchable FetchablePoints
	Log       *slog.Logger
	grants    *metrics.Family
	refused   *metrics.Family
	verdicts  verdicts
}

// Register adds the broker's metrics to a registry.
func (s *Server) Register(r *metrics.Registry) {
	s.grants = r.New("yoink_broker_grants_total", "counter", "Grants the broker signed, by kind (begin, upload, read, objects).")
	s.refused = r.New("yoink_broker_refusals_total", "counter", "Requests the broker refused, by reason.")
}

// Begin is a seal's first request: the run's ID and the recipients to encrypt to.
type Begin struct {
	DataSet     string `json:"dataSet"`
	Kind        string `json:"kind,omitempty"`   // backup, the only one (and the default)
	DataSetKind string `json:"dataSetKind"`      // the data set's kind as the seal's Job names it (--kind): procedure
	Backup      string `json:"backup,omitempty"` // the seal's Backup, which must have finished its capture
}

// BeginAnswer names the run, the recipients and the namespace's chunker key (repository.ChunkerKey).
type BeginAnswer struct {
	Cluster    string   `json:"cluster"`
	Namespace  string   `json:"namespace"` // the seal's, from its token
	Run        string   `json:"run"`
	Recipients []string `json:"recipients"`
	PartSize   int      `json:"partSize"`
	ChunkKey   []byte   `json:"chunkKey"`
	// ObjectKey is the namespace's key of its stored objects' IDs (repository.ObjectIDKey), from which a seal derives
	// the ID of each object it stores, so a retry finds the objects an unsealed attempt wrote (Stored).
	ObjectKey []byte `json:"objectKey"`
}

// Upload asks for the grant of one object of a run.
type Upload struct {
	DataSet string `json:"dataSet"`
	Run     string `json:"run"`
	Name    string `json:"name"`          // data/<nnnnn>.age or manifest.json; an object set's objects/<id>/<nnnnn>.age
	SHA256  string `json:"sha256"`        // base64, which the manifest records and an S3 grant binds
	MD5     string `json:"md5,omitempty"` // base64, which a grant of a backend that verifies MD5 binds
}

// Uploads asks for the grants of several objects of a run at once: a seal's chunks, which it asks for a batch at a
// time, so the broker checks the seal's run once per batch.
type Uploads struct {
	DataSet string         `json:"dataSet"`
	Run     string         `json:"run"`
	Objects []UploadObject `json:"objects"`
}

// UploadObject is one object of Uploads: its name and the checksums of its body.
type UploadObject struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	MD5    string `json:"md5,omitempty"`
}

// UploadsAnswer holds a grant per object, by name.
type UploadsAnswer struct {
	Grants map[string]store.Grant `json:"grants"`
}

// MaxUploads bounds the objects of one Uploads request.
const MaxUploads = 64

// Read asks for a point: a seal its data set's newest, whose object sets it may reuse, and a fetch the one its open
// Restore asks for.
type Read struct {
	DataSet string `json:"dataSet"`
	// Point names a procedure point by its manifest's SHA-256: the only way the fetch account reads.
	Point string `json:"point,omitempty"`
}

// ReadAnswer holds the backup's manifest, a read grant per part and the namespace's key.
type ReadAnswer struct {
	Run      string          `json:"run"`
	Manifest json.RawMessage `json:"manifest"`
	// PointManifest holds a procedure point's manifest exactly as stored, whose SHA-256 is the point's ID (JSON
	// encoding would compact Manifest).
	PointManifest []byte                 `json:"pointManifest,omitempty"`
	Parts         map[string]store.Grant `json:"parts"`
	Identity      string                 `json:"identity"`
}

type refusal struct {
	status int
	reason string
	err    error
}

func (r *refusal) Error() string { return r.err.Error() }

func refuse(status int, reason string, format string, args ...any) error {
	return &refusal{status, reason, fmt.Errorf(format, args...)}
}

// Handler is the broker's HTTP API: POST /v1/begin, /v1/upload, /v1/uploads, /v1/stored, /v1/written, /v1/read, /v1/objects, /v1/catalog, /v1/drill/identity and /v1/drill/record (the drill); GET /v1/recipients (the copier), /healthz.
func (s *Server) Handler(reg *metrics.Registry) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	if reg != nil {
		mux.Handle("GET /metrics", reg.Handler())
	}
	mux.HandleFunc("POST /v1/begin", handle(s, s.begin))
	mux.HandleFunc("POST /v1/upload", handle(s, s.upload))
	mux.HandleFunc("POST /v1/uploads", handle(s, s.uploads))
	mux.HandleFunc("POST /v1/stored", handle(s, s.stored))
	mux.HandleFunc("POST /v1/written", handle(s, s.written))
	mux.HandleFunc("POST /v1/read", handle(s, s.read))
	mux.HandleFunc("POST /v1/objects", handle(s, s.objects))
	mux.HandleFunc("POST /v1/catalog", s.catalog)
	mux.HandleFunc("POST /v1/chain", func(w http.ResponseWriter, r *http.Request) { coordinatorOnly(s, w, r, "chain", s.pointChain) })
	mux.HandleFunc("GET "+RecipientsPath, s.recipients)
	mux.HandleFunc("POST "+DrillIdentityPath, s.drillIdentity)
	mux.HandleFunc("POST "+DrillRecordPath, s.drillRecord)
	return mux
}

func handle[In, Out any](s *Server, f func(context.Context, string, In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind := strings.TrimPrefix(r.URL.Path, "/v1/")
		var in In
		out, err := func() (Out, error) {
			var zero Out
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				return zero, refuse(http.StatusUnauthorized, "no-token", "no bearer token")
			}
			namespace, account, known := s.verdicts.review(token, s.Now())
			if !known {
				var err error
				if namespace, account, err = s.Reviewer.Review(r.Context(), token); err != nil {
					return zero, refuse(http.StatusUnauthorized, "token", "the token is not valid for the broker: %v", err)
				}
				s.verdicts.keepReview(token, namespace, account, s.Now())
			}
			ctx := r.Context()
			switch {
			case account == SealWorker && s.Sealable != nil && (kind == "begin" || kind == "upload" || kind == "uploads" || kind == "read" || kind == "stored" || kind == "written"):
				ctx = context.WithValue(ctx, sealWorkerContextKey{}, true)
			case account == FetchWorker && s.Fetchable != nil && (kind == "read" || kind == "objects"):
				ctx = context.WithValue(ctx, fetchWorkerContextKey{}, true)
			default:
				return zero, refuse(http.StatusForbidden, "account", "%s/%s is no backup worker for this operation", namespace, account)
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
				return zero, refuse(http.StatusBadRequest, "request", "the request is no %s: %v", kind, err)
			}
			return f(ctx, namespace, in)
		}()
		var ref *refusal
		switch {
		case errors.As(err, &ref):
			s.count(s.refused, ref.reason)
			s.Log.Warn("refused", "request", kind, "reason", ref.reason, "error", ref.err.Error())
			http.Error(w, ref.err.Error(), ref.status)
		case err != nil:
			s.count(s.refused, "error")
			s.Log.Error("failed", "request", kind, "error", err.Error())
			http.Error(w, "the broker failed", http.StatusInternalServerError)
		default:
			s.count(s.grants, kind)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}
	}
}

func (s *Server) count(f *metrics.Family, label string) {
	if f != nil {
		f.Add(map[string]string{"kind": label}, 1)
	}
}

// dataSet is the procedure-bound DataSet a seal writes for: one with a Backup that finished its capture.
func (s *Server) dataSet(ctx context.Context, namespace, name string) (repository.DataSet, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: namespace, Name: name}
	if err := d.Validate(); err != nil {
		return d, refuse(http.StatusBadRequest, "name", "%v", err)
	}
	run := "seal:" + namespace + "/" + name + "/" + sealBackup(ctx)
	if s.verdicts.allowed(run, s.Now()) {
		return d, nil
	}
	if err := s.Sealable.Sealable(ctx, namespace, name, sealBackup(ctx)); err != nil {
		return d, refuse(http.StatusForbidden, "data-set", "%s has no captured procedure run to seal: %v", d.String(), err)
	}
	s.verdicts.keepAllowed(run, s.Now())
	return d, nil
}

// fetchable checks that an unfinished Restore of the namespace asks for the point, keeping a positive verdict for
// VerdictsFor: a fetch and a drill ask for a point's objects many times.
func (s *Server) fetchable(ctx context.Context, namespace, dataSet, point string) error {
	key := "fetch:" + namespace + "/" + dataSet + "/" + point
	if s.verdicts.allowed(key, s.Now()) {
		return nil
	}
	if err := s.Fetchable.Fetchable(ctx, namespace, dataSet, point); err != nil {
		return err
	}
	s.verdicts.keepAllowed(key, s.Now())
	return nil
}

// writer opens one of the in-region repositories with the writer's key of the region (config.Key), read at each
// request, so a rotated key needs no restart.
func (s *Server) writer(bucket string) (store.Store, error) {
	key, err := config.Key(s.Config.KeyDir, s.Config.Site)
	if err != nil {
		return nil, fmt.Errorf("the writer key: %w", err)
	}
	return s.Open(bucket, key)
}

// master reads the cluster's restore master: the file's bytes as they are, without surrounding white space (such as
// the 64 random characters a provisioning tool generates), at least repository.MasterBytes.
func (s *Server) master() ([]byte, error) {
	b, err := os.ReadFile(s.Config.MasterFile)
	if err != nil {
		return nil, fmt.Errorf("the restore master: %w", err)
	}
	return []byte(strings.TrimSpace(string(b))), nil
}

type sealBackupContextKey struct{}

func sealBackup(ctx context.Context) string {
	b, _ := ctx.Value(sealBackupContextKey{}).(string)
	return b
}

func (s *Server) begin(ctx context.Context, namespace string, in Begin) (BeginAnswer, error) {
	if in.Backup == "" || in.DataSetKind != repository.KindProcedure || (in.Kind != "" && in.Kind != api.KindBackup) {
		return BeginAnswer{}, refuse(http.StatusForbidden, "kind", "the seal account only begins the backup of a captured procedure run")
	}
	ctx = context.WithValue(ctx, sealBackupContextKey{}, in.Backup)
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return BeginAnswer{}, err
	}
	master, err := s.master()
	if err != nil {
		return BeginAnswer{}, err
	}
	id, err := repository.NamespaceIdentity(master, s.Config.Cluster, namespace)
	if err != nil {
		return BeginAnswer{}, err
	}
	chunkKey, err := repository.ChunkerKey(master, s.Config.Cluster, namespace)
	if err != nil {
		return BeginAnswer{}, err
	}
	objectKey, err := repository.ObjectIDKey(master, s.Config.Cluster, namespace)
	if err != nil {
		return BeginAnswer{}, err
	}
	run := repository.NewRun(s.Now())
	s.Log.Info("begin", "dataSet", d.String(), "run", run)
	return BeginAnswer{
		Cluster: s.Config.Cluster, Namespace: namespace, Run: run, PartSize: s.Config.PartSize,
		Recipients: append(append([]string(nil), s.Config.Escrow...), id.Recipient().String()), ChunkKey: chunkKey, ObjectKey: objectKey,
	}, nil
}

// fresh refuses a run that did not start within the last day: a seal writes into its own, current run only.
func (s *Server) fresh(run string) error {
	t, err := repository.RunTime(run)
	if err != nil {
		return refuse(http.StatusBadRequest, "run", "%v", err)
	}
	now := s.Now()
	if t.After(now.Add(5*time.Minute)) || now.Sub(t) > 24*time.Hour {
		return refuse(http.StatusForbidden, "run", "run %s is not current", run)
	}
	return nil
}

func validSum(sum string) bool {
	b, err := base64.StdEncoding.DecodeString(sum)
	return err == nil && len(b) == 32
}

// validSums refuses an upload's checksums unless its SHA-256 is one and its MD5, if given, one too.
func validSums(sums store.Sums) error {
	if !validSum(sums.SHA256) {
		return refuse(http.StatusBadRequest, "checksum", "sha256 is no base64 SHA-256")
	}
	if b, err := base64.StdEncoding.DecodeString(sums.MD5); sums.MD5 != "" && (err != nil || len(b) != 16) {
		return refuse(http.StatusBadRequest, "checksum", "md5 is no base64 MD5")
	}
	return nil
}

func (s *Server) grant(bucket, key string, sums store.Sums) (store.Grant, error) {
	st, err := s.writer(bucket)
	if err != nil {
		return store.Grant{}, err
	}
	return st.GrantPut(key, sums, s.Config.UploadFor)
}

func (s *Server) upload(ctx context.Context, namespace string, in Upload) (store.Grant, error) {
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return store.Grant{}, err
	}
	return s.uploadGrant(d, in.Run, UploadObject{Name: in.Name, SHA256: in.SHA256, MD5: in.MD5})
}

// uploads grants several objects of one run with one check of the seal's run.
func (s *Server) uploads(ctx context.Context, namespace string, in Uploads) (UploadsAnswer, error) {
	if len(in.Objects) == 0 || len(in.Objects) > MaxUploads {
		return UploadsAnswer{}, refuse(http.StatusBadRequest, "objects", "%d objects: 1 to %d a request", len(in.Objects), MaxUploads)
	}
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return UploadsAnswer{}, err
	}
	answer := UploadsAnswer{Grants: make(map[string]store.Grant, len(in.Objects))}
	for _, o := range in.Objects {
		g, err := s.uploadGrant(d, in.Run, o)
		if err != nil {
			return UploadsAnswer{}, err
		}
		answer.Grants[o.Name] = g
	}
	return answer, nil
}

// uploadGrant grants one create of an object of a run of a data set the seal may write.
func (s *Server) uploadGrant(d repository.DataSet, run string, o UploadObject) (store.Grant, error) {
	if err := s.fresh(run); err != nil {
		return store.Grant{}, err
	}
	sums := store.Sums{SHA256: o.SHA256, MD5: o.MD5}
	if err := validSums(sums); err != nil {
		return store.Grant{}, err
	}
	bucket, key, err := s.uploadTarget(d, run, o.Name)
	if err != nil {
		return store.Grant{}, err
	}
	s.Log.Info("upload", "dataSet", d.String(), "run", run, "object", o.Name)
	return s.grant(bucket, key, sums)
}

// uploadTarget is where a seal's object of a run lies: its bucket and key.
func (s *Server) uploadTarget(d repository.DataSet, run, name string) (string, string, error) {
	bucket := s.Config.BackupBucket
	key, err := d.ObjectKey(run, name)
	switch {
	case repository.IsObjectPartName(name):
		// an object of one of the point's object sets or a chunk, outside its runs, in the objects repository
		// (objects.go); the run's freshness bounds the grant
		bucket = s.Config.ObjectBucket
		key, err = d.ObjectPartKey(name)
	case repository.IsObjectRecordName(name):
		// the record of a stored object, written after its last part, beside its parts
		bucket = s.Config.ObjectBucket
		key, err = d.ObjectRecordKey(strings.Split(name, "/")[1])
	}
	if err != nil {
		return "", "", refuse(http.StatusBadRequest, "name", "%v", err)
	}
	return bucket, key, nil
}

func (s *Server) read(ctx context.Context, namespace string, in Read) (ReadAnswer, error) {
	if seal, _ := ctx.Value(sealWorkerContextKey{}).(bool); seal {
		return s.readNewestPoint(ctx, namespace, in)
	}
	return s.readPoint(ctx, namespace, in)
}

// readAnswer grants the reads of one backup's parts and hands over the namespace's key.
func (s *Server) readAnswer(c store.Store, namespace string, d repository.DataSet, backup repository.Backup, data []byte, m *repository.Manifest) (ReadAnswer, error) {
	answer := ReadAnswer{Run: backup.Run, Manifest: data, Parts: map[string]store.Grant{}}
	for _, p := range m.Payload.Parts {
		g, err := c.GrantGet(backup.Dir+p.Name, "", s.Config.ReadFor)
		if err != nil {
			return ReadAnswer{}, err
		}
		answer.Parts[p.Name] = g
	}
	master, err := s.master()
	if err != nil {
		return ReadAnswer{}, err
	}
	id, err := repository.NamespaceIdentity(master, s.Config.Cluster, namespace)
	if err != nil {
		return ReadAnswer{}, err
	}
	answer.Identity = id.String()
	s.Log.Info("read", "dataSet", d.String(), "run", backup.Run, "parts", len(answer.Parts))
	return answer, nil
}

// RecipientsPath is where the copier asks for a namespace's recipients.
const RecipientsPath = "/v1/recipients"

// Recipients answers which recipients a namespace's backups are encrypted to.
type Recipients struct {
	Recipients []string `json:"recipients"`
}

// recipients answers the copier, and only it, with a namespace's recipients: the trust zone's escrow recipients and the
// namespace's own, derived from the restore master, as a worker's begin names them. The copier encrypts the archive
// buckets' copies to them; they are public keys, and the namespace's key itself never leaves the broker here.
func (s *Server) recipients(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		http.Error(w, "no bearer token", http.StatusUnauthorized)
		return
	}
	namespace, account, err := s.Reviewer.Review(r.Context(), token)
	if err != nil {
		http.Error(w, "the token is not valid for the broker", http.StatusUnauthorized)
		return
	}
	if s.Config.Copier == "" || namespace+"/"+account != s.Config.Copier {
		s.count(s.refused, "recipients-reader")
		http.Error(w, namespace+"/"+account+" is not the copier", http.StatusForbidden)
		return
	}
	of := r.URL.Query().Get("namespace")
	if err := (repository.DataSet{Cluster: s.Config.Cluster, Namespace: of, Name: "recipients"}).Validate(); err != nil {
		http.Error(w, "namespace "+strconv.Quote(of)+" is no Kubernetes name", http.StatusBadRequest)
		return
	}
	master, err := s.master()
	if err == nil {
		var id *age.X25519Identity
		if id, err = repository.NamespaceIdentity(master, s.Config.Cluster, of); err == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Recipients{Recipients: append(append([]string(nil), s.Config.Escrow...), id.Recipient().String())})
			return
		}
	}
	s.Log.Error("recipients", "error", err.Error())
	http.Error(w, "the broker failed", http.StatusInternalServerError)
}

// RecipientsClient asks the broker for a namespace's recipients with the copier's projected token, as a Client.
type RecipientsClient Client

// Recipients asks for one namespace's recipients.
func (c *RecipientsClient) Recipients(ctx context.Context, namespace string) ([]string, error) {
	var answer Recipients
	if err := (*Client)(c).Get(ctx, RecipientsPath+"?namespace="+url.QueryEscape(namespace), &answer, 64<<10); err != nil {
		return nil, err
	}
	return answer.Recipients, nil
}
