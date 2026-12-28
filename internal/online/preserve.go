// A preservation keeps one recovery point beyond its retention (Preservation); the command says what that costs before
// it asks for one.
package online

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// maxPreservationReason is the length of a preservation's reason the CRD takes.
const maxPreservationReason = 256

// PreserveRequest asks to keep a recovery point of a DataSet in a preservation class.
type PreserveRequest struct {
	Namespace, DataSet, Point, Class, Reason string
	// Another asks for one more full copy although the point is Preserved or being preserved in the class already.
	Another bool
}

// Validate checks what a request needs before the cluster is asked anything.
func (r PreserveRequest) Validate() error {
	if r.Namespace == "" || r.DataSet == "" || r.Point == "" {
		return errors.New("name a <namespace>/<data set> and its recovery point with --point")
	}
	if strings.TrimSpace(r.Reason) == "" || utf8.RuneCountInString(r.Reason) > maxPreservationReason {
		return fmt.Errorf("a preservation needs a --reason of up to %d characters", maxPreservationReason)
	}
	return nil
}

// PreservePlan is what a preservation would make, as the person reads it before they confirm.
type PreservePlan struct {
	Request PreserveRequest
	Run     string
	// Bytes are what the largest copy of the point holds, as stored; 0 when the archive API could not measure any.
	Bytes int64
	// Days are the class's lock; 0 when the person may not read the placement.
	Days  int
	Until time.Time
	// Name is the Preservation's name; Create makes one up when it is empty.
	Name string
}

// AlreadyPreservedError refuses one more copy of a point that is Preserved or being preserved in the class.
type AlreadyPreservedError struct {
	// State is "being preserved" or "Preserved until <time>".
	State, Class, Namespace, Name string
}

// Said is the refusal without the command line's way around it.
func (e AlreadyPreservedError) Said() string {
	return fmt.Sprintf("this point is %s in class %s already (Preservation %s/%s)", e.State, e.Class, e.Namespace, e.Name)
}

func (e AlreadyPreservedError) Error() string {
	return e.Said() + "; --another makes a second full copy"
}

// PlanPreserve reads the point from the archive API, the class from the point's plan, where the person may read the
// placement, and refuses a point that is Preserved or being preserved in the class unless the request asks for another.
func PlanPreserve(ctx context.Context, dyn dynamic.Interface, r PreserveRequest, now time.Time) (PreservePlan, error) {
	plan := PreservePlan{Request: r}
	tier, err := plan.readPoint(ctx, dyn)
	if err != nil {
		return plan, err
	}
	classes, placementErr := preservationClasses(ctx, dyn, tier)
	if placementErr == nil {
		names := make([]string, len(classes))
		for i, c := range classes {
			names[i] = c.name
		}
		if plan.Request.Class == "" && len(classes) == 1 {
			plan.Request.Class = classes[0].name
		}
		found := false
		for _, c := range classes {
			if c.name == plan.Request.Class {
				found, plan.Days = true, c.days
			}
		}
		switch {
		case len(classes) == 0:
			return plan, fmt.Errorf("the plan of the point's tier %s declares no preservation class", tier)
		case !found && plan.Request.Class == "":
			return plan, fmt.Errorf("name one of the preservation classes with --class: %s", strings.Join(names, ", "))
		case !found:
			return plan, fmt.Errorf("the plan of the point's tier %s declares the preservation classes %s, not %s", tier, strings.Join(names, ", "), plan.Request.Class)
		}
	} else if plan.Request.Class == "" {
		return plan, fmt.Errorf("name the preservation class with --class: the plan could not be read: %w", placementErr)
	}
	if plan.Days > 0 {
		plan.Until = now.UTC().AddDate(0, 0, plan.Days)
	}
	if r.Another {
		return plan, nil
	}
	list, err := dyn.Resource(api.Preservations).Namespace(r.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return plan, fmt.Errorf("list preservations: %w", err)
	}
	for _, p := range list.Items {
		dataSet, _, _ := unstructured.NestedString(p.Object, "spec", "dataSetRef", "name")
		point, _, _ := unstructured.NestedString(p.Object, "spec", "point")
		class, _, _ := unstructured.NestedString(p.Object, "spec", "class")
		phase, _, _ := unstructured.NestedString(p.Object, "status", "phase")
		if dataSet != r.DataSet || point != r.Point || class != plan.Request.Class || phase == api.PreservationRefused || phase == api.PreservationNotPreserved {
			continue
		}
		state := "being preserved"
		if phase == api.PreservationPreserved {
			until, _, _ := unstructured.NestedString(p.Object, "status", "until")
			state = "Preserved until " + until
		}
		return plan, AlreadyPreservedError{state, class, r.Namespace, p.GetName()}
	}
	return plan, nil
}

// readPoint reads the point's run, size and tier from the archive API.
func (p *PreservePlan) readPoint(ctx context.Context, dyn dynamic.Interface) (tier string, err error) {
	r := p.Request
	list, err := dyn.Resource(archive.RecoveryPoints).Namespace(r.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("read the point from the archive API: %w", err)
	}
	for _, item := range list.Items {
		var rp struct {
			DataSet struct {
				Name string `json:"name"`
			} `json:"dataSet"`
			ID     string `json:"id"`
			Run    string `json:"run"`
			Tier   string `json:"tier"`
			Copies []struct {
				Size *struct {
					StoredBytes int64 `json:"storedBytes"`
				} `json:"size"`
			} `json:"copies"`
		}
		if api.Decode(item.Object, &rp, "spec") != nil || rp.DataSet.Name != r.DataSet || rp.ID != r.Point {
			continue
		}
		p.Run = rp.Run
		for _, c := range rp.Copies {
			if c.Size != nil {
				p.Bytes = max(p.Bytes, c.Size.StoredBytes)
			}
		}
		return rp.Tier, nil
	}
	return "", fmt.Errorf("%s/%s has no recovery point %s", r.Namespace, r.DataSet, r.Point)
}

type preservationClass struct {
	name string
	days int
}

// preservationClasses are the classes the plan of a tier declares, each with the days its store locks.
func preservationClasses(ctx context.Context, dyn dynamic.Interface, tier string) ([]preservationClass, error) {
	tiers, err := dyn.Resource(api.BackupTiers).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list backuptiers: %w", err)
	}
	planName := ""
	for _, t := range tiers.Items {
		if strings.EqualFold(t.GetName(), tier) {
			planName, _, _ = unstructured.NestedString(t.Object, "spec", "planRef")
		}
	}
	if planName == "" {
		return nil, fmt.Errorf("no tier %s", tier)
	}
	plan, err := dyn.Resource(api.BackupPlans).Get(ctx, planName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get backupplan %s: %w", planName, err)
	}
	var spec struct {
		Preservation []struct {
			Name       string `json:"name"`
			SiteRef    string `json:"siteRef"`
			StoreClass string `json:"storeClass"`
		} `json:"preservation"`
	}
	if err := api.Decode(plan.Object, &spec, "spec"); err != nil {
		return nil, err
	}
	out := make([]preservationClass, 0, len(spec.Preservation))
	for _, c := range spec.Preservation {
		site, err := dyn.Resource(api.BackupSites).Get(ctx, c.SiteRef, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("get backupsite %s: %w", c.SiteRef, err)
		}
		name, _, _ := unstructured.NestedString(site.Object, "spec", "stores", c.StoreClass)
		st, err := dyn.Resource(api.BackupStores).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("get backupstore %s: %w", name, err)
		}
		days, _, _ := unstructured.NestedInt64(st.Object, "spec", "immutability", "bucketDefault", "days")
		out = append(out, preservationClass{c.Name, int(days)})
	}
	return out, nil
}

// Text is the plan as the person reads it before they confirm.
func (p PreservePlan) Text() string {
	r := p.Request
	var b strings.Builder
	size := "of a size the archive API could not measure"
	if p.Bytes > 0 {
		size = "of " + store.BytesText(p.Bytes)
	}
	lock := "for the class's days (the placement could not be read)"
	if p.Days > 0 {
		lock = fmt.Sprintf("for %d days, until about %s", p.Days, p.Until.Format("2006-01-02"))
	}
	fmt.Fprintf(&b, "Preserving point %s of %s/%s (run %s) in class %s writes a second, complete copy of it, %s, locked in compliance mode %s.\n",
		r.Point, r.Namespace, r.DataSet, p.Run, r.Class, size, lock)
	b.WriteString("This cannot be undone: no key of the platform can shorten the lock or delete the copy before it ends, and its storage stays occupied all that time.\n")
	b.WriteString("The reason and your user name are stored unencrypted beside the copy and cannot be removed before the lock ends: put no personal data and no secrets in the reason.\n")
	return b.String()
}

// PreservationName is a Preservation's name: its data set's, cut to fit, and a suffix.
func PreservationName(dataSet, suffix string) string {
	return strings.TrimRight(dataSet[:min(len(dataSet), 200)], "-.") + "-" + suffix
}

// Create creates the Preservation and returns its name and UID. Admission records who asked.
func (p PreservePlan) Create(ctx context.Context, dyn dynamic.Interface) (name, uid string, err error) {
	r := p.Request
	name = p.Name
	if name == "" {
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			return "", "", err
		}
		name = PreservationName(r.DataSet, hex.EncodeToString(suffix))
	}
	made, err := dyn.Resource(api.Preservations).Namespace(r.Namespace).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": api.Group + "/" + api.Version, "kind": "Preservation",
		"metadata": map[string]any{"name": name, "namespace": r.Namespace},
		"spec": map[string]any{"dataSetRef": map[string]any{"name": r.DataSet}, "point": r.Point, "class": r.Class,
			"reason": r.Reason},
	}}, metav1.CreateOptions{})
	if err != nil {
		return "", "", err
	}
	return name, string(made.GetUID()), nil
}
