package replay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// materializeStep is what a replay reads of a restore step that puts an object set back.
type materializeStep struct {
	Artifact         string                         `json:"artifact"`
	Destination      string                         `json:"destination"`
	WrittenInventory string                         `json:"writtenInventory"`
	KeysFrom         string                         `json:"keysFrom"`
	Sample           *coordinator.MaterializeSample `json:"sample"`
}

var workDestination = regexp.MustCompile(`^work/([a-z0-9][a-z0-9-]*)$`)

// materialize puts an object set back into a directory of /work or a replay service bucket, as a Restore's materialize step does into its run
// volume: every object of the point's index (or the keys keysFrom names), under its key, from the objects the offline
// restore wrote beside the point, each checked against its size and SHA-256 in the index, which the point's manifest
// vouches for; the index must cover the capture's inventory.
func (r *run) materialize(ctx context.Context, index int, raw json.RawMessage, t target) error {
	label := fmt.Sprintf("restore-%d", index)
	rec := StepReport{Step: api.Step{Name: label}, Phase: "restore", Index: index}
	started := time.Now()
	err := r.materializeInto(ctx, label, raw, t)
	rec.Started, rec.Finished = timeOf(started), timeOf(time.Now())
	rec.State = api.Succeeded
	if err != nil {
		rec.State, rec.Message = api.Failed, err.Error()
	}
	r.report.Steps = append(r.report.Steps, rec)
	if err != nil {
		fmt.Fprintf(r.o.Out, "%s failed: %v\n", label, err)
		return fmt.Errorf("%s: %w", label, err)
	}
	fmt.Fprintf(r.o.Out, "%s succeeded in %s (the object set from %s)\n", label, time.Since(started).Round(time.Millisecond), r.o.ObjectSets)
	return nil
}

func (r *run) materializeInto(ctx context.Context, label string, raw json.RawMessage, t target) error {
	var m materializeStep
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	w := workDestination.FindStringSubmatch(m.Destination)
	binding, bucket := strings.CutPrefix(m.Destination, "target.")
	if w == nil && (!bucket || binding == "" || r.report.Target != "services") {
		return fmt.Errorf("materialize destination %s needs a work directory or a replay-created target bucket", m.Destination)
	}
	if !repository.IsArtifactName(m.Artifact) {
		return errors.New("invalid object set name")
	}
	rawIndex, err := os.ReadFile(filepath.Join(r.dir, "meta", filepath.FromSlash(repository.ObjectSetEntry(m.Artifact))))
	if err != nil {
		return fmt.Errorf("the point's object index of %s: %w", m.Artifact, err)
	}
	var idx repository.BucketIndex
	if err := json.Unmarshal(rawIndex, &idx); err != nil {
		return fmt.Errorf("the point's object index of %s: %w", m.Artifact, err)
	}
	if inventory := r.proc.Artifacts[m.Artifact].Inventory; inventory != "" {
		local, ok := strings.CutPrefix(inventory, "/point/")
		if !ok {
			return fmt.Errorf("the inventory %s is no file of the point", inventory)
		}
		if err := worker.CoversInventory(filepath.Join(r.dir, "point", filepath.FromSlash(local)), idx); err != nil {
			return fmt.Errorf("set %s: %w", m.Artifact, err)
		}
	}
	write := make([]bool, len(idx.Objects))
	if m.KeysFrom != "" {
		local, ok := strings.CutPrefix(m.KeysFrom, "/work/")
		if !ok {
			return fmt.Errorf("keysFrom %s is no file of /work", m.KeysFrom)
		}
		if write, err = worker.ChosenKeys(filepath.Join(r.work, filepath.FromSlash(local)), idx.Objects); err != nil {
			return err
		}
	} else if bucket {
		bounds, err := m.Sample.Bounds()
		if err != nil {
			return err
		}
		for _, i := range worker.ChooseSample(idx.Objects, bounds) {
			write[i] = true
		}
	} else {
		for i := range write {
			write[i] = true
		}
	}
	if r.o.ObjectSets == "" {
		return errors.New("no directory of the point's object sets: the offline restore writes them beside the point (<point>.objectsets)")
	}
	if bucket {
		err = r.materializeBucket(ctx, label, t, binding, m.Artifact, idx.Objects, write)
	} else {
		err = r.materializeWork(w[1], m.Artifact, idx, write)
	}
	if err != nil {
		return err
	}
	if m.WrittenInventory != "" {
		local, ok := strings.CutPrefix(m.WrittenInventory, "/work/")
		if !ok {
			return fmt.Errorf("writtenInventory %s is no file of /work", m.WrittenInventory)
		}
		if err := worker.WriteInventory(filepath.Join(r.work, filepath.FromSlash(local)), idx.Objects, write); err != nil {
			return fmt.Errorf("the inventory of what it wrote: %w", err)
		}
	}
	return nil
}

func (r *run) materializeWork(directory, artifact string, idx repository.BucketIndex, write []bool) error {
	source, err := os.OpenRoot(filepath.Join(r.o.ObjectSets, artifact))
	if err != nil {
		return fmt.Errorf("the object set %s the offline restore wrote: %w", artifact, err)
	}
	defer source.Close()
	dir := filepath.Join(r.work, directory)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dest, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer dest.Close()
	for i, o := range idx.Objects {
		// a key may name data: an error names only the object's position in the index
		if !worker.SafeObjectPath(o.Key) {
			return fmt.Errorf("object %d of set %s: its key is no relative path", i, artifact)
		}
		if err := copyObject(source, dest, o, write[i]); err != nil {
			return fmt.Errorf("object %d of set %s: %w", i, artifact, err)
		}
	}
	return nil
}

// copyObject checks one object the offline restore wrote against its size and SHA-256 and, when write, copies it under
// its key into dest, never over an existing file.
func copyObject(source, dest *os.Root, o repository.BucketObject, write bool) (err error) {
	in, err := source.Open(o.Key)
	if err != nil {
		return errors.New("the offline restore wrote no file of it (replay requires files under their original keys and cannot read numbered files)")
	}
	defer in.Close()
	h := sha256.New()
	var sink io.Writer = h
	if write {
		if d := path.Dir(o.Key); d != "." {
			if err := dest.MkdirAll(d, 0o700); err != nil {
				return err
			}
		}
		out, openErr := dest.OpenFile(o.Key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if openErr != nil {
			return errors.New("its file exists already")
		}
		defer func() {
			err = errors.Join(err, out.Close())
			if err != nil {
				_ = dest.Remove(o.Key)
			}
		}()
		sink = io.MultiWriter(out, h)
	}
	n, err := io.Copy(sink, in)
	if err != nil {
		return err
	}
	if n != o.Size || fmt.Sprintf("%x", h.Sum(nil)) != o.SHA256 {
		return errors.New("its file differs from the size and SHA-256 the point's index records")
	}
	return nil
}
