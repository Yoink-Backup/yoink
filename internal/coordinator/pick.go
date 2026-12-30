package coordinator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Yoink-Backup/yoink/internal/api"
	drills "github.com/Yoink-Backup/yoink/internal/drill"
	"github.com/Yoink-Backup/yoink/internal/externalpoints"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// PointPicker picks a data set's oldest kept point or one by chance among those its repository surely keeps long enough
// for a restore test; "" with why when none qualifies (BrokerCatalogs.PickPoint).
type PointPicker interface {
	PickPoint(ctx context.Context, namespace, dataSet, selection, seed string, before time.Time) (point, why string, err error)
}

// UnreadablePoint is the broker's answer that the point a selection picks cannot be read, in words fit for a status.
type UnreadablePoint string

func (e UnreadablePoint) Error() string { return string(e) }

// pickRetry is how long after a pick that found no point, or failed, it is tried again: every pass would list the data
// set's points anew. A pick that succeeds is never held back.
const pickRetry = 5 * time.Minute

// missedPick is what the last pick of a selection's slot found instead of a point.
type missedPick struct {
	at              time.Time
	reason, message string
}

// choose is the point of a due test (pickPoint), or why it has none, for the DataSet's status. The error of a failed
// pick is the pass's; until it is tried again the status keeps what it found.
func (s *Scheduler) choose(ctx context.Context, ds *unstructured.Unstructured, t dueTest, latest string) (string, *api.UnavailableTest, error) {
	key := string(ds.GetUID()) + "/" + t.selection + "/" + t.slot.Format(time.RFC3339)
	unavailable := func(m missedPick) *api.UnavailableTest {
		return &api.UnavailableTest{Select: t.selection, Site: t.site, Rule: t.rule, Reason: m.reason, Message: m.message}
	}
	if m, ok := s.missed[key]; ok && s.Now().Sub(m.at) < pickRetry {
		return "", unavailable(m), nil
	}
	point, why, err := s.pickPoint(ctx, ds, t.selection, t.slot, latest)
	if err == nil && point != "" {
		delete(s.missed, key)
		return point, nil, nil
	}
	m := missedPick{at: s.Now(), reason: api.ReasonNoEligiblePoint, message: why}
	if err != nil {
		// an error may name URLs: the status says no more of it than what is fit for it
		m.reason, m.message = api.ReasonPickFailed, "the point could not be picked: the broker or the listing could not be read; the coordinator's log says why"
		if unreadable := UnreadablePoint(""); errors.As(err, &unreadable) {
			m.message = string(unreadable)
		}
		err = fmt.Errorf("pick the %s point of DataSet %s/%s: %w", t.selection, ds.GetNamespace(), ds.GetName(), err)
	}
	if s.missed == nil {
		s.missed = map[string]missedPick{}
	}
	s.missed[key] = m
	return "", unavailable(m), err
}

// pickPoint is the point a slot's restore test of a selection restores: the newest one (latest), or one picked among
// the kept points, of a Sealed data set by the broker and of an External one from its policy's listing. A random pick's
// seed is the data set's identity and the slot, so every pass, also of a restarted coordinator, picks alike until the
// slot's Restore holds the choice.
func (s *Scheduler) pickPoint(ctx context.Context, ds *unstructured.Unstructured, selection string, slot time.Time, latest string) (string, string, error) {
	if selection == api.SelectLatest {
		return latest, "", nil
	}
	seed := string(ds.GetUID()) + "/" + slot.UTC().Format(time.RFC3339)
	if points, _, _ := unstructured.NestedString(ds.Object, "spec", "points"); points != api.PointsExternal {
		if s.Points == nil {
			return "", "", errors.New("no broker to pick a point with")
		}
		return s.Points.PickPoint(ctx, ds.GetNamespace(), ds.GetName(), selection, seed, slot)
	}
	if s.Kube == nil {
		return "", "", errors.New("no journal to read the listing from")
	}
	policy := ds.GetLabels()[LabelExternalPolicy]
	cm, err := s.Kube.CoreV1().ConfigMaps(s.Journal).Get(ctx, listingName(policy), metav1.GetOptions{})
	if err != nil {
		return "", "", fmt.Errorf("the listing of policy %s: %w", policy, err)
	}
	var listed []externalpoints.Point
	if err := unpackJSON(cm.BinaryData[listingKey], &listed); err != nil {
		return "", "", fmt.Errorf("the listing of policy %s: %w", policy, err)
	}
	resource, kept := ds.GetAnnotations()[AnnotationExternalResource], s.Now().Add(drills.TestMargin)
	var older, newer []externalpoints.Point
	for _, p := range listed {
		switch {
		case !p.Ready || p.Resource != resource || (!p.Expires.IsZero() && !p.Expires.After(kept)):
		case selection == api.SelectOldest || p.Created.Before(slot):
			older = append(older, p)
		default:
			newer = append(newer, p)
		}
	}
	id := func(p externalpoints.Point) string { return p.ID }
	if selection == api.SelectOldest {
		slices.SortFunc(older, func(a, b externalpoints.Point) int { return a.Created.Compare(b.Created) })
	} else {
		older, newer = drills.Shuffle(older, seed, id), drills.Shuffle(newer, seed, id)
	}
	if picked := append(older, newer...); len(picked) > 0 {
		return picked[0].ID, "", nil
	}
	return "", fmt.Sprintf("the listing of policy %s holds no ready point of the data set's store that stays kept for another %s", policy, drills.TestMargin), nil
}
