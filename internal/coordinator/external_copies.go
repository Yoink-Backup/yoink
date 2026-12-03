package coordinator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// AnnotationCopiesGone names, on an External DataSet, the copies a person confirms are gone at the points' maker:
// their names (yoink-copy-...), separated by commas or spaces. The coordinator records the confirmation in the
// journal, after which the annotation may go.
var AnnotationCopiesGone = api.Key("external-copies-gone")

const (
	// maxExternalCopies is how many copies a data set's ledger in the journal holds, the newest.
	maxExternalCopies = 500
	// maxOpenCopies is how many copies that are not dealt with a DataSet's status names, the newest.
	maxOpenCopies = 64
	// externalCopiesKey is the key of a data set's ledger in its ConfigMap: JSON, gzip-compressed.
	externalCopiesKey = "copies.json.gz"
)

// ExternalCopy is one entry of a data set's ledger of copies in the journal: a copy a restore of an external point
// made, or may have made, that is not dealt with. The entry is written when the restore steps start, before any
// copy exists, and follows the Restore's status; it leaves the ledger once the copy is released, shown reachable
// only privately by a restore that ended and keeps it, or known never to have been made. So it outlives a Restore
// that is deleted with its copy still there, and is what the DataSet's warnings come from.
type ExternalCopy struct {
	// CopyName is the name the coordinator gave the copy, ID its name at its maker's once a report or a listing
	// named it.
	CopyName string `json:"copyName"`
	ID       string `json:"id,omitempty"`
	// Restore and UID are the Restore's.
	Restore string `json:"restore"`
	UID     string `json:"uid"`
	// Finished is when the Restore ended; unset while it runs, and for good when it was deleted before it ended.
	Finished string `json:"finished,omitempty"`
	// PublicSince is since when the copy counts as reachable publicly; unset for one shown reachable only privately.
	PublicSince string `json:"publicSince,omitempty"`
	// ExposedSince is since when a step's state showed the copy reachable publicly (restoreExternal.ExposedSince).
	ExposedSince string `json:"exposedSince,omitempty"`
	// Restricted is a copy whose access list its steps showed within the policy's allowed addresses.
	Restricted bool `json:"restricted,omitempty"`
	// Observed is when the policy's listing last showed the copy, ObservedID its ID there. ObservedExposedSince is
	// since when the listing shows it admitting addresses beyond the allowed ones, ObservedExposedSeconds how long
	// it did in the stretches a later listing ended: the platform's own observation, beside what the steps report.
	Observed               string `json:"observed,omitempty"`
	ObservedID             string `json:"observedID,omitempty"`
	ObservedExposedSince   string `json:"observedExposedSince,omitempty"`
	ObservedExposedSeconds int64  `json:"observedExposedSeconds,omitempty"`
	// Accessed is when the newest reading of the copy by the procedure's access action ended, AccessUnknown why it told
	// nothing of the copy, which counts as exposed.
	Accessed      string `json:"accessed,omitempty"`
	AccessUnknown string `json:"accessUnknown,omitempty"`
	// Unreleased says why the copy may still exist at the points' maker.
	Unreleased string `json:"unreleased,omitempty"`
	// ConfirmedGone is when a person confirmed that the copy is gone, by naming it in the DataSet's annotation
	// (AnnotationCopiesGone): the one way a copy the platform could not release leaves the DataSet's warnings. The
	// entry stays as the record of that confirmation.
	ConfirmedGone string `json:"confirmedGone,omitempty"`
}

// ExternalCopiesName names the ConfigMap in the journal that holds a data set's ledger of copies.
func ExternalCopiesName(namespace, dataSet string) string {
	return fmt.Sprintf("yoink-external-copies-%x", sha256.Sum256([]byte(namespace+"/"+dataSet)))[:48]
}

// ExternalCopies reads a data set's ledger of copies from the journal, oldest first; none when no restore of its
// points left one.
func ExternalCopies(ctx context.Context, kube kubernetes.Interface, journal, namespace, dataSet string) ([]ExternalCopy, error) {
	cm, err := kube.CoreV1().ConfigMaps(journal).Get(ctx, ExternalCopiesName(namespace, dataSet), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return unpackCopies(cm.BinaryData[externalCopiesKey]), nil
}

// unpackCopies reads a ledger; one that does not read back is empty, and the next write replaces it.
func unpackCopies(raw []byte) []ExternalCopy {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	var copies []ExternalCopy
	if json.NewDecoder(zr).Decode(&copies) != nil {
		return nil
	}
	return copies
}

// changeCopies rewrites a data set's ledger as change returns it, the newest maxExternalCopies, and shows the copies
// that are not dealt with in the DataSet's status.external.openCopies. A ledger that stays as it is is not written,
// and a data set that never had a copy gets neither a ledger nor the status field.
func changeCopies(ctx context.Context, kube kubernetes.Interface, platform dynamic.Interface, journal, namespace, dataSet string, change func([]ExternalCopy) []ExternalCopy) error {
	maps := kube.CoreV1().ConfigMaps(journal)
	name := ExternalCopiesName(namespace, dataSet)
	cm, err := maps.Get(ctx, name, metav1.GetOptions{})
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return err
	}
	var copies []ExternalCopy
	if !missing {
		copies = unpackCopies(cm.BinaryData[externalCopiesKey])
	}
	before, err := json.Marshal(copies)
	if err != nil {
		return err
	}
	copies = change(copies)
	if len(copies) > maxExternalCopies {
		copies = copies[len(copies)-maxExternalCopies:]
	}
	raw, err := json.Marshal(copies)
	if err != nil {
		return err
	}
	if missing && len(copies) == 0 {
		return nil
	}
	if !bytes.Equal(before, raw) {
		var packed bytes.Buffer
		zw := gzip.NewWriter(&packed)
		if _, err := zw.Write(raw); err != nil {
			return err
		}
		if err := zw.Close(); err != nil {
			return err
		}
		if missing {
			_, err = maps.Create(ctx, &core.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: journal, Name: name, Labels: map[string]string{api.Key("component"): "external-copies"},
					Annotations: map[string]string{api.Key("data-set"): namespace + "/" + dataSet}},
				BinaryData: map[string][]byte{externalCopiesKey: packed.Bytes()},
			}, metav1.CreateOptions{})
		} else {
			copy := cm.DeepCopy()
			copy.BinaryData = map[string][]byte{externalCopiesKey: packed.Bytes()}
			_, err = maps.Update(ctx, copy, metav1.UpdateOptions{})
		}
		if err != nil {
			return err
		}
	}
	// the status is written also for a ledger that stayed as it is: an earlier write of it may have failed
	open := slices.DeleteFunc(slices.Clone(copies), func(c ExternalCopy) bool { return c.ConfirmedGone != "" })
	if len(open) > maxOpenCopies {
		open = open[len(open)-maxOpenCopies:]
	}
	for i := range open {
		if len(open[i].Unreleased) > maxListError {
			open[i].Unreleased = open[i].Unreleased[:maxListError]
		}
	}
	patch, err := json.Marshal(map[string]any{"status": map[string]any{"external": map[string]any{"openCopies": open}}})
	if err != nil {
		return err
	}
	_, err = platform.Resource(BoundSets).Namespace(namespace).Patch(ctx, dataSet, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "yoink-external"}, "status")
	if apierrors.IsNotFound(err) {
		return nil // the journal keeps the ledger of a data set that is gone
	}
	return err
}

// trackCopy writes what a Restore's status says of its copy into its data set's ledger, from the start of the restore
// steps on. The entry leaves the ledger once the copy is dealt with: released, never made, or reachable only
// privately when the Restore ended and keeps it (a beside's copy, kept on purpose).
func (r *Runner) trackCopy(ctx context.Context, restore *unstructured.Unstructured, spec restoreSpec, status restoreStatus) error {
	x := status.External
	if x == nil || spec.DataSetRef.Name == "" {
		return nil
	}
	entry := ExternalCopy{CopyName: x.CopyName, Restore: restore.GetName(), UID: string(restore.GetUID()), PublicSince: x.PublicSince, ExposedSince: x.ExposedSince, Unreleased: x.Unreleased}
	if x.Copy != nil {
		entry.ID, entry.Restricted = x.Copy.ID, x.Copy.Restricted
	}
	finished := api.RestoreFinished(status.Phase)
	if finished {
		entry.Finished = stamp(r.Now())
	}
	dealtWith := x.Released != "" || (x.Copy == nil && x.PublicSince == "") || (finished && x.Unreleased == "" && x.PublicSince == "")
	err := changeCopies(ctx, r.Kube, r.Platform, r.Journal, restore.GetNamespace(), spec.DataSetRef.Name, func(copies []ExternalCopy) []ExternalCopy {
		i := slices.IndexFunc(copies, func(have ExternalCopy) bool { return have.UID == entry.UID })
		switch {
		case i < 0 && dealtWith:
		case i < 0:
			copies = append(copies, entry)
		case dealtWith:
			copies = slices.Delete(copies, i, i+1)
		default:
			if copies[i].Finished != "" {
				entry.Finished = copies[i].Finished
			}
			entry.ConfirmedGone = copies[i].ConfirmedGone
			// what the listing observed is the lister's to write
			entry.Observed, entry.ObservedID = copies[i].Observed, copies[i].ObservedID
			entry.ObservedExposedSince, entry.ObservedExposedSeconds = copies[i].ObservedExposedSince, copies[i].ObservedExposedSeconds
			entry.Accessed, entry.AccessUnknown = copies[i].Accessed, copies[i].AccessUnknown
			copies[i] = entry
		}
		return copies
	})
	if err != nil {
		return fmt.Errorf("the copy's entry in the journal: %w", err)
	}
	return nil
}

// confirmCopiesGone records in the ledger that a person confirmed the copies of the Restores with these UIDs gone.
func confirmCopiesGone(ctx context.Context, kube kubernetes.Interface, platform dynamic.Interface, journal, namespace, dataSet string, uids []string, at time.Time) error {
	return changeCopies(ctx, kube, platform, journal, namespace, dataSet, func(copies []ExternalCopy) []ExternalCopy {
		for i := range copies {
			if slices.Contains(uids, copies[i].UID) && copies[i].ConfirmedGone == "" {
				copies[i].ConfirmedGone = stamp(at)
			}
		}
		return copies
	})
}

// observeCopies records in a data set's ledger what a listing at time at showed of its copies: each entry's copy by
// the name the coordinator gave it, and whether it admits addresses beyond the allowed ones. A stretch of exposure
// starts with the first listing that shows it and ends with the first that shows the copy restricted, private or
// gone.
func observeCopies(ctx context.Context, kube kubernetes.Interface, platform dynamic.Interface, journal, namespace, dataSet string, listed []externalpoints.ListedCopy, at time.Time) error {
	return changeCopies(ctx, kube, platform, journal, namespace, dataSet, func(copies []ExternalCopy) []ExternalCopy {
		for i := range copies {
			c := &copies[i]
			if c.ConfirmedGone != "" {
				continue
			}
			j := slices.IndexFunc(listed, func(l externalpoints.ListedCopy) bool { return l.Name == c.CopyName })
			exposed := j >= 0 && listed[j].Exposed()
			if j >= 0 {
				c.Observed, c.ObservedID = stamp(at), listed[j].ID
			}
			since, err := time.Parse(time.RFC3339, c.ObservedExposedSince)
			switch {
			case exposed && c.ObservedExposedSince == "":
				c.ObservedExposedSince = stamp(at)
			case !exposed && err == nil:
				c.ObservedExposedSeconds += max(int64(at.Sub(since)/time.Second), 0)
				c.ObservedExposedSince = ""
			}
		}
		return copies
	})
}
