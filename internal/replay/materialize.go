package replay

import (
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
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// materializeStep is what a replay reads of a restore step that puts an object set back.
type materializeStep struct {
	Artifact         string `json:"artifact"`
	Destination      string `json:"destination"`
	WrittenInventory string `json:"writtenInventory"`
	KeysFrom         string `json:"keysFrom"`
}

var workDestination = regexp.MustCompile(`^work/([a-z0-9][a-z0-9-]*)$`)

// materialize puts an object set back into a directory of /work, as a Restore's materialize step does into its run
// volume: every object of the point's index (or the keys keysFrom names), under its key, from the objects the offline
// restore wrote beside the point, each checked against its size and SHA-256 in the index, which the point's manifest
// vouches for; the index must cover the capture's inventory. A destination in the target's object store is not
// replayed.
func (r *run) materialize(index int, raw json.RawMessage) error {
	label := fmt.Sprintf("restore-%d", index)
	rec := StepReport{Step: api.Step{Name: label}, Phase: "restore", Index: index}
	started := time.Now()
	err := r.materializeInto(raw)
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

func (r *run) materializeInto(raw json.RawMessage) error {
	var m materializeStep
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	w := workDestination.FindStringSubmatch(m.Destination)
	if w == nil {
		return fmt.Errorf("it puts the object set %s into %s: a replay puts object sets back only into a directory of /work; restore the set with the offline restore, which writes its objects", m.Artifact, m.Destination)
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
		if write, err = worker.ChosenKeys(filepath.Join(r.dir, "work", filepath.FromSlash(local)), idx.Objects); err != nil {
			return err
		}
	} else {
		for i := range write {
			write[i] = true
		}
	}
	if r.o.ObjectSets == "" {
		return errors.New("no directory of the point's object sets: the offline restore writes them beside the point (<point>.objectsets)")
	}
	source, err := os.OpenRoot(filepath.Join(r.o.ObjectSets, m.Artifact))
	if err != nil {
		return fmt.Errorf("the object set %s the offline restore wrote: %w", m.Artifact, err)
	}
	defer source.Close()
	dir := filepath.Join(r.dir, "work", w[1])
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
			return fmt.Errorf("object %d of set %s: its key is no relative path", i, m.Artifact)
		}
		if err := copyObject(source, dest, o, write[i]); err != nil {
			return fmt.Errorf("object %d of set %s: %w", i, m.Artifact, err)
		}
	}
	if m.WrittenInventory != "" {
		local, ok := strings.CutPrefix(m.WrittenInventory, "/work/")
		if !ok {
			return fmt.Errorf("writtenInventory %s is no file of /work", m.WrittenInventory)
		}
		if err := worker.WriteInventory(filepath.Join(r.dir, "work", filepath.FromSlash(local)), idx.Objects, write); err != nil {
			return fmt.Errorf("the inventory of what it wrote: %w", err)
		}
	}
	return nil
}

// copyObject checks one object the offline restore wrote against its size and SHA-256 and, when write, copies it under
// its key into dest, never over an existing file.
func copyObject(source, dest *os.Root, o repository.BucketObject, write bool) (err error) {
	in, err := source.Open(o.Key)
	if err != nil {
		return errors.New("the offline restore wrote no file of it (keys that collide on disk are numbered there, which a replay does not read)")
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
		out, err := dest.OpenFile(o.Key, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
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
