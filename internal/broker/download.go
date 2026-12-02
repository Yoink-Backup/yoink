package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// A download hands a person the plaintext of a recovery point's file, or of all its files as one tar, without a
// restore. The broker is the only component that holds the cluster's restore master, so it is the one that decrypts:
// no key ever leaves it, and no other component holds one for downloads. It serves the archive API's ServiceAccount
// (Config.Archive) alone, which forwards the person the cluster's API server authenticated; the broker then asks the
// cluster itself, with a SubjectAccessReview of that person, whether they may get recoverypoints/download of the point
// in its namespace (DownloadAuthorizer), and records every download it serves (DownloadRecorder, a log line and its
// metrics). One request reads at most MaxDownload bytes from an offset, so a large file is read in requests that each
// end within the API server's request timeout.

// MaxDownload is the most one download request reads.
const MaxDownload = 64 << 20

// The headers of a download's answer: the length of the whole file or tar, and the file's SHA-256 (sha256:<hex>).
const (
	SizeHeader   = "Yoink-Size"
	DigestHeader = "Yoink-Digest"
)

// DownloadUser is the person a download is for, as the cluster's API server authenticated them.
type DownloadUser struct {
	Name   string              `json:"name"`
	UID    string              `json:"uid,omitempty"`
	Groups []string            `json:"groups,omitempty"`
	Extra  map[string][]string `json:"extra,omitempty"`
}

// DownloadRequest asks for a range of a point's file (Path, as the point's file list names it: /point/<path>), or of
// the tar of all its files (no Path). Length 0 reads MaxDownload bytes.
type DownloadRequest struct {
	User      DownloadUser `json:"user"`
	Namespace string       `json:"namespace"`
	DataSet   string       `json:"dataSet"`
	Run       string       `json:"run"`
	Path      string       `json:"path,omitempty"`
	Offset    int64        `json:"offset,omitempty"`
	Length    int64        `json:"length,omitempty"`
}

// DownloadAuthorizer asks the cluster whether a person may download a point (by its RecoveryPoint name) of a namespace:
// allowed, and the cluster's reason when not.
type DownloadAuthorizer interface {
	MayDownload(ctx context.Context, user DownloadUser, namespace, point string) (bool, string, error)
}

// DownloadRecord is one download the broker served: who downloaded which file (empty: the point's tar) of which point,
// from where, how many bytes, when, and the failure that ended it early.
type DownloadRecord struct {
	User               string
	Cluster, Namespace string
	DataSet, Run, Path string
	Offset, Bytes      int64
	Time               time.Time
	Err                error
}

// DownloadRecorder keeps a download's record where the cluster's people find it: an Event on the DataSet.
type DownloadRecorder interface {
	RecordDownload(ctx context.Context, r DownloadRecord) error
}

// downloadPoint is what a download reads: the point's chunk index and the store and identity its chunks open with.
type downloadPoint struct {
	index    *repository.ChunkIndex
	objects  store.Store
	identity *age.X25519Identity
	dataSet  repository.DataSet
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	in, err := s.admitDownload(r, w)
	var ref *refusal
	if err != nil {
		reason := "error"
		if errors.As(err, &ref) {
			reason = ref.reason
		}
		s.count(s.refused, "download-"+reason)
		if reason == "person" {
			s.countDownload(in, "refused", 0)
		}
		s.Log.Warn("download refused", "user", in.User.Name, "namespace", in.Namespace, "dataSet", in.DataSet, "point", in.Run,
			"file", in.Path, "reason", reason, "error", err.Error())
		if ref != nil {
			http.Error(w, ref.err.Error(), ref.status)
		} else {
			http.Error(w, "the broker failed", http.StatusInternalServerError)
		}
		return
	}
	p, target, err := s.downloadTarget(r.Context(), in)
	if err != nil {
		status, message := http.StatusInternalServerError, "the broker failed"
		if errors.As(err, &ref) {
			status, message = ref.status, ref.err.Error()
		}
		s.Log.Warn("download failed", "user", in.User.Name, "namespace", in.Namespace, "dataSet", in.DataSet, "point", in.Run,
			"file", in.Path, "error", err.Error())
		http.Error(w, message, status)
		return
	}
	length := in.Length
	if length == 0 {
		length = MaxDownload
	}
	offset := min(in.Offset, target.Size)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(min(length, target.Size-offset), 10))
	w.Header().Set(SizeHeader, strconv.FormatInt(target.Size, 10))
	if target.Digest != "" {
		w.Header().Set(DigestHeader, target.Digest)
	}
	w.WriteHeader(http.StatusOK)
	started := s.Now()
	n, err := target.WriteRange(r.Context(), w, p.index, p.chunk, offset, length)
	record := DownloadRecord{User: in.User.Name, Cluster: s.Config.Cluster, Namespace: in.Namespace, DataSet: in.DataSet, Run: in.Run,
		Path: in.Path, Offset: offset, Bytes: n, Time: started, Err: err}
	s.recordDownload(r.Context(), record)
	if err != nil {
		// the answer's length tells the reader that it ended early
		panic(http.ErrAbortHandler)
	}
}

// admitDownload reads a download request of the archive API's account and checks with the cluster that its person may
// download the point.
func (s *Server) admitDownload(r *http.Request, w http.ResponseWriter) (DownloadRequest, error) {
	var in DownloadRequest
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return in, refuse(http.StatusUnauthorized, "no-token", "no bearer token")
	}
	namespace, account, known := s.verdicts.review(token, s.Now())
	if !known {
		var err error
		if namespace, account, err = s.Reviewer.Review(r.Context(), token); err != nil {
			return in, refuse(http.StatusUnauthorized, "token", "the token is not valid for the broker: %v", err)
		}
		s.verdicts.keepReview(token, namespace, account, s.Now())
	}
	if s.Config.Archive == "" || s.Downloads == nil || namespace+"/"+account != s.Config.Archive {
		return in, refuse(http.StatusForbidden, "account", "%s/%s is not the archive API", namespace, account)
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		return in, refuse(http.StatusBadRequest, "request", "the request is no download: %v", err)
	}
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	switch _, runErr := repository.RunTime(in.Run); {
	case in.User.Name == "":
		return in, refuse(http.StatusBadRequest, "request", "a download names the person it is for")
	case d.Validate() != nil:
		return in, refuse(http.StatusBadRequest, "name", "%v", d.Validate())
	case runErr != nil:
		return in, refuse(http.StatusBadRequest, "run", "%v", runErr)
	case in.Offset < 0 || in.Length < 0 || in.Length > MaxDownload:
		return in, refuse(http.StatusBadRequest, "range", "a download reads 0 to %d bytes from an offset of at least 0", MaxDownload)
	case in.Path != "" && !strings.HasPrefix(in.Path, archive.FileRoot):
		return in, refuse(http.StatusBadRequest, "path", "a point's file is named %s<path>", archive.FileRoot)
	}
	allowed, reason, err := s.Downloads.MayDownload(r.Context(), in.User, in.Namespace, archive.PointName(in.DataSet, in.Run))
	if err != nil {
		return in, fmt.Errorf("ask the cluster whether %s may download: %w", in.User.Name, err)
	}
	if !allowed {
		return in, refuse(http.StatusForbidden, "person", "%s may not get recoverypoints/%s of %s in namespace %s: %s",
			in.User.Name, archive.DownloadSubresource, archive.PointName(in.DataSet, in.Run), in.Namespace, reason)
	}
	return in, nil
}

// downloadTarget reads the point's chunk index from the cluster's repository and finds the file or tar to read.
func (s *Server) downloadTarget(ctx context.Context, in DownloadRequest) (*downloadPoint, *repository.Download, error) {
	d := repository.DataSet{Cluster: s.Config.Cluster, Namespace: in.Namespace, Name: in.DataSet}
	dir, err := d.BackupDir(in.Run)
	if err != nil {
		return nil, nil, refuse(http.StatusBadRequest, "run", "%v", err)
	}
	backups, err := s.writer(s.Config.BackupBucket)
	if err != nil {
		return nil, nil, err
	}
	objects, err := s.writer(s.Config.ObjectBucket)
	if err != nil {
		return nil, nil, err
	}
	listed, err := backups.List(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	if !slices.ContainsFunc(listed, func(o store.Object) bool { return o.Key == dir+repository.ManifestName }) {
		return nil, nil, refuse(http.StatusNotFound, "no-backup", "%s has no point %s", d, in.Run)
	}
	raw, err := backups.Get(ctx, dir+repository.ManifestName, "", "", maxManifest)
	if err != nil {
		return nil, nil, err
	}
	m, err := repository.ReadManifest(raw)
	if err != nil {
		return nil, nil, fmt.Errorf("the manifest of %s: %w", dir, err)
	}
	if m.Kind != repository.KindProcedure || m.Payload.Format != repository.PointArchive || m.Checks[repository.ChunksCheck] == "" {
		return nil, nil, refuse(http.StatusConflict, "point", "%s %s is no chunked procedure point, whose files a download reads", d, in.Run)
	}
	master, err := s.master()
	if err != nil {
		return nil, nil, err
	}
	id, err := repository.NamespaceIdentity(master, s.Config.Cluster, in.Namespace)
	if err != nil {
		return nil, nil, err
	}
	index, err := pointChunks(ctx, repository.BucketGetter(backups, repository.Backup{DataSet: d, Run: in.Run, Dir: dir}), m, id)
	if err != nil {
		return nil, nil, fmt.Errorf("the chunk index of %s %s: %w", d, in.Run, err)
	}
	p := &downloadPoint{index: index, objects: objects, identity: id, dataSet: d}
	if in.Path == "" {
		return p, repository.TarDownload(index), nil
	}
	target, err := repository.FileDownload(index, strings.TrimPrefix(in.Path, archive.FileRoot))
	if err != nil {
		return nil, nil, refuse(http.StatusNotFound, "path", "%v", err)
	}
	return p, target, nil
}

// pointChunks decrypts a point's archive as far as its chunk index.
func pointChunks(ctx context.Context, get repository.Getter, m *repository.Manifest, id age.Identity) (*repository.ChunkIndex, error) {
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := repository.Fetch(ctx, get, m, w, id)
		_ = w.CloseWithError(err)
		done <- err
	}()
	_, index, err := repository.ReadPointIndexes(r, m.Checks)
	// the rest of the archive is not needed: stop the fetch
	_ = r.CloseWithError(errors.New("the chunk index is read"))
	if fetchErr := <-done; err == nil && index == nil {
		err = errors.Join(errors.New("the point has no chunk index"), fetchErr)
	}
	return index, err
}

// chunk is a repository.ChunkReader: one chunk's stored copy from the objects repository, checked and decrypted.
func (p *downloadPoint) chunk(ctx context.Context, x *repository.ChunkIndex, i int) ([]byte, error) {
	c := x.Chunks[i]
	part := c.Parts[0]
	key, err := p.dataSet.ObjectPartKey(part.Name)
	if err != nil {
		return nil, err
	}
	sealed, err := p.objects.Get(ctx, key, part.VersionID, "", part.Size+1)
	if err != nil {
		return nil, err
	}
	if int64(len(sealed)) != part.Size || store.Checksum(sealed) != part.SHA256 {
		return nil, errors.New("a stored chunk is not as indexed")
	}
	return repository.OpenStored(sealed, c, p.identity)
}

// recordDownload keeps a served download in the broker's log, its metrics and the cluster's Events.
func (s *Server) recordDownload(ctx context.Context, r DownloadRecord) {
	outcome := "served"
	attrs := []any{"user", r.User, "cluster", r.Cluster, "namespace", r.Namespace, "dataSet", r.DataSet, "point", r.Run,
		"file", r.Path, "offset", r.Offset, "bytes", r.Bytes, "time", r.Time.UTC().Format(time.RFC3339)}
	if r.Err != nil {
		outcome = "failed"
		s.Log.Warn("download", append(attrs, "outcome", outcome, "error", r.Err.Error())...)
	} else {
		s.Log.Info("download", append(attrs, "outcome", outcome)...)
	}
	s.countDownload(DownloadRequest{Namespace: r.Namespace, DataSet: r.DataSet}, outcome, r.Bytes)
	if s.Audit == nil {
		return
	}
	// the Event outlives the request that asked for the download
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.Audit.RecordDownload(ctx, r); err != nil {
		s.Log.Error("the download's Event", "namespace", r.Namespace, "dataSet", r.DataSet, "point", r.Run, "error", err.Error())
	}
}

// countDownload counts a download by its data set and outcome (served, failed, refused) and its bytes.
func (s *Server) countDownload(in DownloadRequest, outcome string, bytes int64) {
	labels := map[string]string{"namespace": in.Namespace, "dataSet": in.DataSet}
	if s.downloadBytes != nil && outcome != "refused" {
		s.downloadBytes.Add(labels, float64(bytes))
	}
	if s.downloads != nil {
		labels["outcome"] = outcome
		s.downloads.Add(labels, 1)
	}
}
