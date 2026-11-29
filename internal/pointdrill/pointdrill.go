// Package pointdrill is the restore test of a bucket point's files by an engine of their own: Fetch writes a selection
// of the newest point's files into a directory, decrypted with the namespace's key, which the broker hands only to the
// drill, and each checked against its size and SHA-256; an engine started on that directory in the same pod, which
// reaches nothing, checks what it restored and writes its checks into a file; Record writes the dated drill record of
// both into the records' repository through the broker's grant. Only counts are printed, never a file's name or content.
//
// The selection keeps a point's files small enough for a throwaway target: the files directly below each Top prefix
// (an engine's metadata), and below each Smallest prefix only the subdirectory whose files are the smallest together
// (one of its data sets).
package pointdrill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// Selection says which of a point's files the drill fetches.
type Selection struct {
	Top      []string // prefixes whose direct files are fetched
	Smallest []string // prefixes below which the smallest subdirectory is fetched
}

// State is what Fetch leaves for Record: the drill's run, the point it fetched and what it wrote.
type State struct {
	Run         string    `json:"run"`
	Backup      string    `json:"backup"`
	Tier        string    `json:"tier"`
	Started     time.Time `json:"started"`
	DataStarted time.Time `json:"dataStarted"` // when the point's data was taken
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	Error       string    `json:"error,omitempty"`
}

// Result is what the engine's check wrote: its checks, each with a count or a short word as its detail.
type Result struct {
	Checks []worker.Check `json:"checks"`
}

// Drill fetches and records one data set's drills.
type Drill struct {
	DataSet       repository.DataSet
	Remote        *s3.Client // reads the copy's points store
	Points        string     // that store's bucket
	ObjectsClient *s3.Client // reads the objects store of the copy's site
	Objects       string     // that store's bucket
	Broker        *broker.DrillClient
	HTTP          *http.Client
	Version       string
	Now           func() time.Time
	Out           io.Writer
}

// failure is a step of the fetch that failed, named by a fixed description: an error of the object storage or the file
// system names a key or a path, which neither the record nor the log may hold.
type failure string

func (f failure) Error() string { return string(f) }

// step names a failed step of the fetch by its fixed description, leaving the error's own text out.
func step(description string, err error) error {
	if err == nil {
		return nil
	}
	return failure(description)
}

// Fetch writes the selection of the newest point's files below dir, at their keys, and the drill's state to state. A
// failure is written into the state too, so that Record records it, by the description of the step that failed only.
func (d *Drill) Fetch(ctx context.Context, sel Selection, dir, state string) error {
	s := State{Started: d.Now().UTC()}
	s.Run = repository.NewRun(s.Started)
	err := d.fetch(ctx, sel, dir, &s)
	if err != nil {
		s.Error = err.Error()
	}
	data, _ := json.Marshal(s)
	if werr := os.WriteFile(state, data, 0o600); werr != nil {
		return errors.Join(err, werr)
	}
	fmt.Fprintf(d.Out, "fetched %d files (%d bytes) of %s, run %s\n", s.Files, s.Bytes, d.DataSet, s.Backup)
	return err
}

func (d *Drill) fetch(ctx context.Context, sel Selection, dir string, s *State) error {
	listed, err := d.Remote.List(ctx, d.Points, d.DataSet.Prefix()+"backups/")
	if err != nil {
		return step("list the points", err)
	}
	backups := repository.Catalog(listed)[d.DataSet]
	if len(backups) == 0 {
		return failure("no point")
	}
	b := backups[len(backups)-1]
	data, err := d.Remote.Get(ctx, d.Points, b.Dir+repository.ManifestName, 4<<20)
	if err != nil {
		return step("read the point's manifest", err)
	}
	m, err := repository.ReadManifest(data)
	if err != nil {
		return step("read the point's manifest", err)
	}
	if m.Payload.Format != repository.BucketIndexFormat {
		return failure("the point holds no index of files")
	}
	s.Backup, s.Tier, s.DataStarted = b.Run, m.Tier, m.Started
	id, err := d.Broker.Identity(ctx, d.DataSet.Namespace, d.DataSet.Name)
	if err != nil {
		return step("get the namespace's key", err)
	}
	var plain bytes.Buffer
	if err := repository.Fetch(ctx, repository.BucketGetter(d.Remote, d.Points, b), m, &plain, id); err != nil {
		return step("read the point's index", err)
	}
	var index repository.BucketIndex
	if err := json.Unmarshal(plain.Bytes(), &index); err != nil {
		return step("read the point's index", err)
	}
	for _, o := range Select(index.Objects, sel) {
		if err := d.writeFile(ctx, dir, o, id); err != nil {
			return err
		}
		s.Files++
		s.Bytes += o.Size
	}
	if s.Files == 0 {
		return failure("the selection holds no file of the point")
	}
	return nil
}

// Select keeps the files of the selection.
func Select(objects []repository.BucketObject, sel Selection) []repository.BucketObject {
	keep := map[string]bool{}
	for _, top := range sel.Top {
		for _, o := range objects {
			if rest, ok := strings.CutPrefix(o.Key, top); ok && rest != "" && !strings.Contains(rest, "/") {
				keep[o.Key] = true
			}
		}
	}
	for _, below := range sel.Smallest {
		sizes := map[string]int64{}
		for _, o := range objects {
			if rest, ok := strings.CutPrefix(o.Key, below); ok {
				if sub, _, nested := strings.Cut(rest, "/"); nested {
					sizes[sub] += o.Size
				}
			}
		}
		subs := make([]string, 0, len(sizes))
		for sub := range sizes {
			subs = append(subs, sub)
		}
		sort.Slice(subs, func(i, j int) bool {
			if sizes[subs[i]] != sizes[subs[j]] {
				return sizes[subs[i]] < sizes[subs[j]]
			}
			return subs[i] < subs[j]
		})
		if len(subs) == 0 {
			continue
		}
		for _, o := range objects {
			if strings.HasPrefix(o.Key, below+subs[0]+"/") {
				keep[o.Key] = true
			}
		}
	}
	var out []repository.BucketObject
	for _, o := range objects {
		if keep[o.Key] {
			out = append(out, o)
		}
	}
	return out
}

// writeFile writes one file below dir at its key.
func (d *Drill) writeFile(ctx context.Context, dir string, o repository.BucketObject, id *age.X25519Identity) error {
	path := filepath.Join(dir, filepath.FromSlash(o.Key))
	if !filepath.IsLocal(filepath.FromSlash(o.Key)) {
		return failure("a file's key is no path inside the directory")
	}
	// readable by the pod's group, whose engine runs as a user of its own
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return step("create a restored file's directory", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return step("create a restored file", err)
	}
	err = d.writeParts(ctx, f, o, id)
	if cerr := f.Close(); err == nil {
		err = step("write a restored file", cerr)
	}
	return err
}

// writeParts writes one file's parts, each checked against the index before it is decrypted and the whole against its
// size and SHA-256.
func (d *Drill) writeParts(ctx context.Context, f *os.File, o repository.BucketObject, id *age.X25519Identity) error {
	whole := sha256.New()
	var size int64
	for _, p := range o.Parts {
		key, err := d.DataSet.ObjectPartKey(p.Name)
		if err != nil {
			return step("name a stored part", err)
		}
		sealed, err := d.ObjectsClient.Get(ctx, d.Objects, key, repository.PartSize+1<<20)
		if err != nil {
			return step("read a stored part", err)
		}
		if int64(len(sealed)) != p.Size || s3.Checksum(sealed) != p.SHA256 {
			return failure("a stored part does not match its size and SHA-256 in the index")
		}
		plain, err := repository.Open(sealed, id)
		if err != nil {
			return step("decrypt a stored part", err)
		}
		whole.Write(plain)
		size += int64(len(plain))
		if _, err := f.Write(plain); err != nil {
			return step("write a restored file", err)
		}
	}
	if size != o.Size || hex.EncodeToString(whole.Sum(nil)) != o.SHA256 {
		return failure("a restored file does not match its size and SHA-256")
	}
	return nil
}

// Record writes the drill record of the fetch's state and the engine's checks; it passes only when the fetch did and
// every check passed. A missing or unreadable result is a failed check.
func (d *Drill) Record(ctx context.Context, state, result string) (worker.Record, error) {
	var s State
	data, err := os.ReadFile(state)
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	if err != nil {
		return worker.Record{}, fmt.Errorf("the fetch's state: %w", err)
	}
	finished := d.Now().UTC()
	rec := worker.Record{
		Schema: api.RecordSchema, Type: "drill", Version: d.Version, Run: s.Run, Cluster: d.DataSet.Cluster,
		Namespace: d.DataSet.Namespace, DataSet: d.DataSet.Name, Backup: s.Backup, Tier: s.Tier, Started: s.Started,
		Finished: finished, CopyDeleted: true, RTOSeconds: finished.Sub(s.Started).Seconds(),
	}
	if !s.DataStarted.IsZero() {
		rec.DataAgeSeconds = s.Started.Sub(s.DataStarted).Seconds()
	}
	fetch := worker.Check{Name: "fetch", Result: "PASS", Detail: fmt.Sprintf("%d files", s.Files)}
	if s.Error != "" {
		fetch.Result, fetch.Detail = "FAIL", s.Error
	}
	rec.Checks = append(rec.Checks, fetch)
	var r Result
	if data, err := os.ReadFile(result); err != nil {
		rec.Checks = append(rec.Checks, worker.Check{Name: "engine", Result: "FAIL", Detail: "no result"})
	} else if err := json.Unmarshal(data, &r); err != nil || len(r.Checks) == 0 {
		rec.Checks = append(rec.Checks, worker.Check{Name: "engine", Result: "FAIL", Detail: "unreadable result"})
	} else {
		rec.Checks = append(rec.Checks, r.Checks...)
	}
	rec.Result = "PASS"
	for _, c := range rec.Checks {
		if c.Result != "PASS" {
			rec.Result = "FAIL"
		}
	}
	body, err := json.MarshalIndent(rec, "", " ")
	if err != nil {
		return rec, err
	}
	if err := d.Broker.WriteRecord(ctx, d.HTTP, d.DataSet.Namespace, d.DataSet.Name, rec.Run, body); err != nil {
		return rec, err
	}
	fmt.Fprintf(d.Out, "drill %s run %s: %s\n", d.DataSet, rec.Run, rec.Result)
	if rec.Result != "PASS" {
		return rec, errors.New("the drill failed")
	}
	return rec, nil
}
