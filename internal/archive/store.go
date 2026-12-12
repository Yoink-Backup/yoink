package archive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/Yoink-Backup/yoink/internal/parallel"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Errors that the API translates into Kubernetes status responses.
var (
	ErrNotFound         = errors.New("no such step log")
	ErrExists           = errors.New("the step log is kept already")
	ErrMetadataTooLarge = fmt.Errorf("encoded step log metadata exceeds %d bytes", MaxRequestBytes)
)

// prefix is where the logs lie in the bucket.
const prefix = "logs/"

// Store keeps StepLogs in one bucket: each log's object in clear without the log, and the log encrypted to the
// identity's recipient. It never replaces a kept log.
type Store struct {
	// Open opens the log bucket, of any backend whose driver can remove an object (store.Remover), at each request,
	// so a rotated key needs no restart.
	Open     func() (store.Store, error)
	Identity *age.X25519Identity
	Now      func() time.Time
}

func (s Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// key is where a StepLog's objects lie, without their extension.
func key(namespace, name string) (string, error) {
	uid, step, pod, err := ParseName(name)
	if err != nil {
		return "", err
	}
	return prefix + path.Join(namespace, uid, step, pod), nil
}

// storedStepLog records which encrypted object belongs to the published metadata.
// Earlier records omit BodyByUID and use the shared .age key.
type storedStepLog struct {
	StepLog
	BodyByUID bool `json:"bodyByUID,omitempty"`
}

func (log *storedStepLog) bodyKey(base string) string {
	if log.BodyByUID {
		return base + "." + url.PathEscape(string(log.UID)) + ".age"
	}
	return base + ".age"
}

// Put keeps a new StepLog: the log first, then its object, so a listed object always has its log. The object is
// written only if none lies there, so two writers of the same log keep the first one.
func (s Store) Put(ctx context.Context, log *StepLog) error {
	return s.put(ctx, log, false)
}

// DryRunPut checks a create against the bucket and the encoded metadata limit without writing either object.
func (s Store) DryRunPut(ctx context.Context, log *StepLog) error {
	return s.put(ctx, log, true)
}

func (s Store) put(ctx context.Context, log *StepLog, dryRun bool) error {
	base, err := key(log.Namespace, log.Name)
	if err != nil {
		return err
	}
	c, err := s.Open()
	if err != nil {
		return err
	}
	if _, err := c.Head(ctx, base+".json", ""); err == nil {
		return ErrExists
	} else if store.StatusOf(err) != http.StatusNotFound {
		return err
	}
	meta := log.DeepCopy()
	meta.Log = ""
	meta.TypeMeta = metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "StepLog"}
	meta.UID = uuid.NewUUID()
	meta.CreationTimestamp = metav1.NewTime(s.now().UTC().Truncate(time.Second))
	meta.ResourceVersion = "1"
	record := storedStepLog{StepLog: *meta, BodyByUID: true}
	clear, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(clear) > MaxRequestBytes {
		return ErrMetadataTooLarge
	}
	if dryRun {
		return nil
	}
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, s.Identity.Recipient())
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, log.Log); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	body := record.bodyKey(base)
	if _, err := store.Create(ctx, c, body, sealed.Bytes()); err != nil {
		return err
	}
	if _, err := store.Create(ctx, c, base+".json", clear); err != nil {
		if store.StatusOf(err) == http.StatusPreconditionFailed {
			// A different create published its metadata. Only our private body is discarded.
			if r, ok := c.(store.Remover); ok {
				if cleanupErr := r.Delete(ctx, body); cleanupErr != nil {
					return fmt.Errorf("remove unpublished step log: %w", cleanupErr)
				}
			}
			return ErrExists
		}
		return err
	}
	*log = *meta.DeepCopy()
	return nil
}

// Meta reads a StepLog without its log: its clear object only, which is all a delete needs, so a log the identity
// cannot decrypt or whose encrypted half is gone still goes.
func (s Store) Meta(ctx context.Context, namespace, name string) (*StepLog, error) {
	base, err := key(namespace, name)
	if err != nil {
		return nil, ErrNotFound
	}
	c, err := s.Open()
	if err != nil {
		return nil, err
	}
	record, err := s.object(ctx, c, base+".json")
	if err != nil {
		return nil, err
	}
	return &record.StepLog, nil
}

// Get reads a StepLog with its log.
func (s Store) Get(ctx context.Context, namespace, name string) (*StepLog, error) {
	base, err := key(namespace, name)
	if err != nil {
		return nil, ErrNotFound
	}
	c, err := s.Open()
	if err != nil {
		return nil, err
	}
	log, err := s.object(ctx, c, base+".json")
	if err != nil {
		return nil, err
	}
	sealed, err := c.Get(ctx, log.bodyKey(base), "", "", 2*MaxLog)
	if err != nil {
		return nil, notFound(err)
	}
	r, err := age.Decrypt(bytes.NewReader(sealed), s.Identity)
	if err != nil {
		return nil, fmt.Errorf("decrypt the log of %s/%s: %w", namespace, name, err)
	}
	plain, err := store.ReadLimited(r, 2*MaxLog)
	if err != nil {
		return nil, err
	}
	log.Log = string(plain)
	return &log.StepLog, nil
}

func (s Store) object(ctx context.Context, c store.Store, key string) (*storedStepLog, error) {
	raw, err := c.Get(ctx, key, "", "", MaxRequestBytes)
	if err != nil {
		return nil, notFound(err)
	}
	var log storedStepLog
	if err := json.Unmarshal(raw, &log); err != nil {
		return nil, fmt.Errorf("the step log %s: %w", key, err)
	}
	log.Log = ""
	current(&log.StepLog)
	return &log, nil
}

// current reads a kept StepLog under the API's present names: one an earlier release kept names the group and the label
// keys it had then, and lies in the bucket for the run's whole history, so its run's selector and prune still find it.
func current(log *StepLog) {
	log.TypeMeta = metav1.TypeMeta{APIVersion: GroupVersion.String(), Kind: "StepLog"}
	for _, want := range []string{LabelRun, LabelStep, LabelAttempt} {
		_, name, _ := strings.Cut(want, "/")
		for k, v := range log.Labels {
			if k != want && strings.HasSuffix(k, "/"+name) {
				delete(log.Labels, k)
				log.Labels[want] = v
			}
		}
	}
}

func notFound(err error) error {
	if store.StatusOf(err) == http.StatusNotFound {
		return ErrNotFound
	}
	return err
}

// List reads the StepLogs of a namespace, or of every namespace for "", without their logs, sorted by namespace and
// name.
func (s Store) List(ctx context.Context, namespace string) ([]StepLog, error) {
	where := prefix
	if namespace != "" {
		where += namespace + "/"
	}
	c, err := s.Open()
	if err != nil {
		return nil, err
	}
	objects, err := c.List(ctx, where)
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, o := range objects {
		if strings.HasSuffix(o.Key, ".json") {
			keys = append(keys, o.Key)
		}
	}
	const metadataReaders = 4
	read := make([]*storedStepLog, len(keys))
	err = parallel.Each(ctx, len(keys), metadataReaders, func(ctx context.Context, i int) error {
		log, err := s.object(ctx, c, keys[i])
		if errors.Is(err, ErrNotFound) {
			return nil // deleted since the listing
		}
		read[i] = log
		return err
	})
	if err != nil {
		return nil, err
	}
	var out []StepLog
	for _, log := range read {
		if log != nil {
			out = append(out, log.StepLog)
		}
	}
	slices.SortFunc(out, func(a, b StepLog) int {
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	return out, nil
}

// Delete removes a StepLog: its object first, so it is no longer listed, then its log; either already gone is no error.
func (s Store) Delete(ctx context.Context, namespace, name string) error {
	base, err := key(namespace, name)
	if err != nil {
		return ErrNotFound
	}
	c, err := s.Open()
	if err != nil {
		return err
	}
	r, ok := c.(store.Remover)
	if !ok {
		return fmt.Errorf("the log bucket's driver %s removes no object", c.Capabilities().Driver)
	}
	record, err := s.object(ctx, c, base+".json")
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.Delete(ctx, base+".json"); err != nil {
		return err
	}
	return r.Delete(ctx, record.bodyKey(base))
}
