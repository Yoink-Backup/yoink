package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/statusview"
)

// pointView is a recovery point as the console shows it, in the cluster whose archive API read it, with the copies the
// plan of its tier names now (nil when they cannot be read: then no copy is called missing or unplanned).
type pointView struct {
	archive.RecoveryPoint
	Place   place
	Cluster string
	Planned []placement.PlannedCopy
}

// Href is the point's page, below its data set's: /clusters/<cluster>/namespaces/<namespace>/datasets/<data set>/points/<run>.
func (p pointView) Href() string {
	return p.Place.dataSetHref(p.Cluster, p.Namespace, p.Spec.DataSet.Name) + "/points/" + p.Spec.Run
}

// DataSetHref is the page of the point's data set, which only a data set that exists has.
func (p pointView) DataSetHref() string {
	return p.Place.dataSetHref(p.Cluster, p.Namespace, p.Spec.DataSet.Name)
}

// shortID is a point ID as people compare it: its algorithm and the first 12 digits of its digest.
func shortID(id string) string {
	algorithm, digest, ok := strings.Cut(id, ":")
	if !ok || len(digest) <= 12 || strings.Trim(digest, "0123456789abcdefABCDEF") != "" {
		return id
	}
	return algorithm + ":" + digest[:12]
}

// pointsHref links to the recovery point list in the requested scope.
func pointsHref(cluster, namespace, dataSet string) string {
	filters := url.Values{}
	if dataSet != "" {
		filters.Set("dataset", dataSet)
	}
	return place{Fleet: true}.listHref("points", cluster, namespace, filters, "")
}

// SetHref is where the point's data set's name leads: its page when readable, otherwise its archived points.
func (p pointView) SetHref(readable bool) string {
	if p.Spec.DataSet.Exists && readable {
		return p.DataSetHref()
	}
	return pointsHref(p.Cluster, p.Namespace, p.Spec.DataSet.Name)
}

// When is when the backup finished, the point's time; its run's time when the manifest gave none.
func (p pointView) When() time.Time {
	if p.Spec.Finished != nil {
		return p.Spec.Finished.Time
	}
	t, _ := repository.RunTime(p.Spec.Run)
	return t
}

const pointMinuteLayout = "2 Jan 2006 15:04 UTC"

// Label names the point by its time: "27 Nov 2026 08:01 UTC".
func (p pointView) Label() string { return p.When().UTC().Format(pointMinuteLayout) }

// pointTimeLabels add precision only where the displayed points would otherwise have the same timestamp.
func pointTimeLabels[T any](points []T, when func(T) time.Time, identifier func(T) string) []string {
	minutes, seconds := make(map[time.Time]int), make(map[time.Time]int)
	for _, p := range points {
		at := when(p).UTC()
		minutes[at.Truncate(time.Minute)]++
		seconds[at.Truncate(time.Second)]++
	}
	labels := make([]string, len(points))
	for i, p := range points {
		at := when(p).UTC()
		switch {
		case seconds[at.Truncate(time.Second)] > 1:
			labels[i] = at.Format("2 Jan 2006 15:04:05 UTC") + " · " + identifier(p)
		case minutes[at.Truncate(time.Minute)] > 1:
			labels[i] = at.Format("2 Jan 2006 15:04:05 UTC")
		default:
			labels[i] = at.Format(pointMinuteLayout)
		}
	}
	return labels
}

func pointTableLabels(points []pointView) []string {
	return pointTimeLabels(points, pointView.When, func(p pointView) string { return cmp.Or(p.Spec.ID, p.Spec.Run) })
}

// Size is the payload's plain size in words: a procedure point's index archive, not its data.
func (p pointView) Size() string { return api.ByteSize(p.Spec.Size) }

// Captured is what the point captured, before compression and encryption, in words: what a restore of it writes;
// "Not recorded" for a point whose manifest could not be read.
func (p pointView) Captured() string {
	if p.Spec.LogicalBytes == 0 {
		return "Not recorded"
	}
	return api.ByteSize(p.Spec.LogicalBytes)
}

// Stored describes the point's total measured storage and, for a partial total, how many copies it covers.
func (p pointView) Stored() string {
	measured := 0
	for _, copy := range p.Spec.Copies {
		if copy.Size != nil {
			measured++
		}
	}
	if measured == 0 {
		return "Not measured"
	}
	size := api.ByteSize(p.Spec.StoredBytes)
	if measured < len(p.Spec.Copies) {
		return fmt.Sprintf("%s (%d of %d copies measured)", size, measured, len(p.Spec.Copies))
	}
	return size
}

// Shares reports whether a copy of the point references objects other points may share: then its stored size counts
// them in full, and its unique size leaves the shared ones out.
func (p pointView) Shares() bool {
	return slices.ContainsFunc(p.Spec.Copies, func(c archive.PointCopy) bool { return c.Size != nil && c.Size.ReferencedBytes > 0 })
}

// MadeByHref is the page of the run that made the point; "" when the manifest names none.
func (p pointView) MadeByHref() string {
	if p.Spec.MadeBy == nil {
		return ""
	}
	return p.Place.runHref(p.Cluster, p.Namespace, p.Spec.MadeBy.Name)
}

// copyView is one copy of a point: its site, the plan's copies there and the site's failure domain, its state in words
// and tone with what a state other than complete means (Why), and until when its manifest is locked.
type copyView struct {
	Site, Copy, FailureDomain, Bucket, State, Tone, Why string
	LockedUntil                                         *metav1.Time
	// Stored is what the site holds for the copy, its own objects and every object it references; Unique the part no
	// other point of the data set there references; "" where the platform could not measure it.
	Stored, Unique string
	// Unplanned says that no copy of the plan lies at the site: the copy stays restorable until its lock ends
	Unplanned bool
}

type pointCopies []copyView

type copyListEntry struct {
	copyView
	Sites []string
}

// ListEntries shares one list entry among planned complete copies with the same known lock and displayed size.
func (copies pointCopies) ListEntries() []copyListEntry {
	type details struct {
		lock   time.Time
		stored string
	}
	var entries []copyListEntry
	shared := make(map[details]int)
	for _, c := range copies {
		if c.State == "Complete" && !c.Unplanned && c.LockedUntil != nil && c.Stored != "" {
			key := details{c.LockedUntil.UTC(), c.Stored}
			if i, ok := shared[key]; ok {
				entries[i].Sites = append(entries[i].Sites, c.Site)
				continue
			}
			shared[key] = len(entries)
		}
		entries = append(entries, copyListEntry{copyView: c, Sites: []string{c.Site}})
	}
	return entries
}

// CopiesAtAGlance is the point's copies in one pill: how many of them are complete, red when one is missing or lacks
// parts, grey while some were not checked.
func (p pointView) CopiesAtAGlance() pill {
	copies := p.Copies()
	complete, tone := 0, "ok"
	for _, c := range copies {
		switch c.Tone {
		case "ok":
			complete++
		case "fail":
			tone = "fail"
		default:
			if tone == "ok" {
				tone = "off"
			}
		}
	}
	if len(copies) == 0 {
		return pill{Tone: "fail", Word: "None found"}
	}
	return pill{Tone: tone, Word: fmt.Sprintf("%d of %d complete", complete, len(copies))}
}

type lockSummary struct {
	End  *metav1.Time
	Note string
}

// LockSummary describes the earliest observed lock end and how widely it applies.
func (p pointView) LockSummary() lockSummary {
	var summary lockSummary
	known := 0
	for _, copy := range p.Spec.Copies {
		end := copy.LockedUntil
		if end == nil {
			continue
		}
		known++
		if summary.End != nil && !end.Equal(summary.End) {
			summary.Note = "Earliest copy lock"
		}
		if summary.End == nil || end.Before(summary.End) {
			summary.End = end
		}
	}
	if known > 0 && known < len(p.Spec.Copies) {
		summary.Note = fmt.Sprintf("Earliest known · %d of %d locks read", known, len(p.Spec.Copies))
	}
	return summary
}

// Copies are the point's copies by site, in words: each copy found, and each site the plan names where none is, as
// missing.
func (p pointView) Copies() pointCopies {
	at := map[string][]placement.PlannedCopy{}
	for _, c := range p.Planned {
		at[c.Site] = append(at[c.Site], c)
	}
	names := func(site string) (string, string) {
		var n []string
		domain := ""
		for _, c := range at[site] {
			n, domain = append(n, c.Name), c.FailureDomain
		}
		return strings.Join(n, ", "), domain
	}
	found := map[string]bool{}
	copies := make([]copyView, 0, len(p.Spec.Copies))
	for _, c := range p.Spec.Copies {
		v := copyView{Site: c.Site, Bucket: c.Bucket, LockedUntil: c.LockedUntil}
		v.Copy, v.FailureDomain = names(c.Site)
		if c.Size != nil {
			v.Stored = api.ByteSize(c.Size.StoredBytes)
			if c.Size.UniqueBytes != nil {
				v.Unique = api.ByteSize(*c.Size.UniqueBytes)
			}
		}
		v.Unplanned = p.Planned != nil && len(at[c.Site]) == 0
		found[c.Site] = true
		switch c.State {
		case repository.CopyVisible:
			v.State, v.Tone = "Complete", "ok"
		case repository.CopyMissingParts:
			v.State, v.Tone, v.Why = "Parts missing", "fail", "the store lacks some of the copy's objects"
		default:
			// nothing is known to be wrong: no tone
			v.State, v.Tone, v.Why = "Not checked", "off", "the copy's parts were not checked"
		}
		if v.Unplanned {
			v.Why = strings.TrimPrefix(v.Why+"; no copy of the plan lies at this site, and this one stays restorable until its lock ends", "; ")
		}
		copies = append(copies, v)
	}
	for _, c := range p.Planned {
		if found[c.Site] {
			continue
		}
		found[c.Site] = true
		v := copyView{Site: c.Site, State: "Missing", Tone: "fail", Why: "the plan of the point's tier names a copy at this site, and none is there"}
		v.Copy, v.FailureDomain = names(c.Site)
		copies = append(copies, v)
	}
	return copies
}

// withPlans adds to each point the copies the plan of its tier names, read once per tier with the person's client.
func withPlans(ctx context.Context, dyn dynamic.Interface, points []pointView) {
	plans := map[string][]placement.PlannedCopy{}
	for i := range points {
		tier := strings.ToLower(points[i].Spec.Tier)
		if tier == "" {
			continue
		}
		copies, ok := plans[tier]
		if !ok {
			copies, _ = placement.CopiesOf(ctx, dyn, tier) // unreadable: no copy is called missing or unplanned
			plans[tier] = copies
		}
		points[i].Planned = copies
	}
}

// Engine is the source's engine and the tool that read it, in the manifest's order of keys.
func (p pointView) Engine() []string {
	keys := make([]string, 0, len(p.Spec.Engine))
	for k := range p.Spec.Engine {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	words := make([]string, 0, len(keys))
	for _, k := range keys {
		words = append(words, k+" "+p.Spec.Engine[k])
	}
	return words
}

// pointIndex is the points of a scope, newest first, or why they cannot be shown.
type pointIndex struct {
	Points []pointView
	Notice string
}

// pointListNotice explains why the archive could not list recovery points in the requested scope.
func pointListNotice(err error, namespace string) string {
	switch {
	case apierrors.IsForbidden(err):
		if namespace == "" {
			return "Recovery points need the right to list recoverypoints in every namespace."
		}
		return "Recovery points need the right to list recoverypoints in " + namespace + "."
	case apierrors.IsUnauthorized(err):
		return "The archive API did not accept your sign-in."
	default:
		return "The archive API does not answer, so the points cannot be shown now."
	}
}

// readPoints reads the recovery points of a namespace ("" every one), of one data set when it names one.
func readPoints(ctx context.Context, dyn dynamic.Interface, here place, cluster, namespace, dataSet string) pointIndex {
	points, err := statusview.ReadRecoveryPoints(ctx, dyn, namespace, dataSet)
	if err != nil {
		return pointIndex{Notice: pointListNotice(err, namespace)}
	}
	index := pointIndex{Points: make([]pointView, len(points))}
	for i, p := range points {
		index.Points[i] = pointView{RecoveryPoint: p, Place: here, Cluster: cluster}
	}
	withPlans(ctx, dyn, index.Points)
	return index
}

// whyNoRestore says why a point cannot be restored into the DataSet of its name now (set, nil when none exists): a point
// restores only into a registered procedure-bound DataSet that protects the store it was taken of. "" when it can.
func whyNoRestore(p archive.RecoveryPoint, set *statusview.DataSet) string {
	name, ns, reg := p.Spec.DataSet.Name, p.Namespace, p.Spec.Registration
	switch {
	case p.Spec.ID == "":
		return "No copy's manifest could be read, so the point has no ID to restore by."
	case set == nil && reg == nil:
		return fmt.Sprintf("No DataSet %s exists in %s now, and the point records no store: the console cannot tell which store to recreate.", name, ns)
	case set == nil:
		return fmt.Sprintf("No DataSet %s exists in %s now. Recreate the store %s %s; its DataSet comes back with it, and this point restores into it.",
			name, ns, reg.Subject.Kind, reg.Subject.Name)
	case reg == nil:
		return fmt.Sprintf("The point records no store, so the console cannot tell whether the DataSet %s protects the one it was taken of.", name)
	}
	now, was := set.Binding.Subject, reg.Subject
	if now.APIVersion != was.APIVersion || now.Kind != was.Kind || now.Name != was.Name {
		return fmt.Sprintf("The DataSet %s now protects another store, %s %s; this point is of %s %s.", name, now.Kind, now.Name, was.Kind, was.Name)
	}
	if set.Binding.State != "Registered" {
		return fmt.Sprintf("The DataSet %s is not registered now (%s): its store may be missing or not ready. This point restores once the DataSet is registered again.",
			name, set.Binding.State)
	}
	return ""
}

// pointPage is a recovery point's page: what it holds, where its copies lie and until when, how it was made, and its
// restore test and restore, or why it cannot be restored now.
type pointPage struct {
	Viewer     viewer
	Point      pointView
	CanReadSet bool
	// FilesNote says why the point's files are not listed.
	FilesNote string
	// NoRestore says why the point cannot be restored now; Restore are its two restores when it can, each opening its
	// form on the data set's page with this point chosen.
	NoRestore string
	Restore   []restoreChoice
	// MayDownload says whether the person may download the point's files; NoDownload says why not, in one sentence.
	MayDownload bool
	NoDownload  string
}

// DownloadHref downloads one of the point's files (by its path in the file list), or all of them as a tar (no path).
func (v pointPage) DownloadHref(file string) string {
	href := v.Point.Href() + "/download"
	if file != "" {
		href += "?" + url.Values{"path": {file}}.Encode()
	}
	return href
}

// Title is the page's title: the point's name, then its data set's, each with its kind.
func (v pointPage) Title() string {
	return "Point of " + v.Point.Label() + " · data set " + v.Point.Spec.DataSet.Name + " · Yoink!"
}

// pointMissing is a point page that shows no point: the cluster has none of that name, the person may not read it, or
// the archive API does not answer.
type pointMissing struct {
	Viewer                        viewer
	Cluster, Namespace, Name, Run string
	Heading, Message, List        string
}

// showPoint serves a recovery point's page: /namespaces/<namespace>/datasets/<name>/points/<run> below its cluster.
func showPoint(page *template.Template, clients func(string) (kubernetes.Interface, dynamic.Interface, error),
	read func(context.Context, string, string) (Status, error), here place, who func(context.Context, string) viewer, holders RightHolders) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		htmlHeaders(w)
		token := bearer(r.Header)
		if token == "" {
			writeError(w, http.StatusUnauthorized)
			return
		}
		namespace, name, run := r.PathValue("namespace"), r.PathValue("name"), r.PathValue("run")
		if _, err := repository.RunTime(run); err != nil || r.URL.RawQuery != "" || !statusview.ValidNamespace(namespace) || len(validation.IsDNS1123Subdomain(name)) != 0 {
			writeError(w, http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		viewerRead := make(chan viewer, 1)
		go func() { viewerRead <- who(ctx, token) }()
		core, dyn, err := clients(token)
		if err != nil {
			clientFailed(w, r, page, here.Cluster, err)
			return
		}
		point, err := statusview.ReadRecoveryPoint(ctx, dyn, namespace, archive.PointName(name, run))
		missing := pointMissing{Cluster: here.Cluster, Namespace: namespace, Name: name, Run: run,
			List: pointsHref(here.Cluster, namespace, name)}
		code := http.StatusOK
		switch {
		case apierrors.IsUnauthorized(err):
			writeError(w, http.StatusUnauthorized)
			return
		case errors.Is(err, context.DeadlineExceeded):
			readFailed(w, r, page, here.Cluster, err)
			return
		case isPointNotFound(err):
			code = http.StatusNotFound
			missing.Heading, missing.Message = "No such point", fmt.Sprintf("The repositories hold no point %s of %s.", run, name)
		case apierrors.IsForbidden(err):
			code = http.StatusForbidden
			missing.Heading, missing.Message = "You may not read this point", "Opening this point needs the right to get recoverypoints in "+namespace+"."
		case err != nil:
			code = http.StatusServiceUnavailable
			missing.Heading, missing.Message = "The point cannot be shown now", "The archive API does not answer, so the point cannot be shown now."
		}
		if err != nil {
			missing.Viewer = <-viewerRead
			servePage(w, r, page, "point-missing", missing, code)
		} else {
			points := []pointView{{RecoveryPoint: point, Place: here, Cluster: here.Cluster}}
			withPlans(r.Context(), dyn, points)
			v := pointPage{Point: points[0]}
			if point.Files == nil {
				v.FilesNote = "The point's file list could not be read."
			}
			v.MayDownload, v.NoDownload = mayDownload(ctx, core, holders, namespace, point.Name)
			var set *statusview.DataSet
			if point.Spec.DataSet.Exists {
				// a DataSet the archive API saw that the console cannot read is never called missing
				if s, err := read(ctx, token, namespace); err == nil {
					if i := slices.IndexFunc(s.DataSets, func(d statusview.DataSet) bool { return d.Name == name }); i >= 0 {
						set = &s.DataSets[i]
					}
				}
				if set == nil {
					v.NoRestore = "The DataSet " + name + " could not be read now, so the console cannot tell whether this point restores into it."
				}
			}
			v.CanReadSet = set != nil
			if v.NoRestore == "" {
				v.NoRestore = whyNoRestore(point, set)
			}
			if v.NoRestore == "" {
				page := here.dataSetHref(here.Cluster, namespace, name)
				// whether the person may is the form's to say: it knows the right and who holds it
				v.Restore = restoreChoices(func(do string) string {
					return withQuery(page, url.Values{"do": {do}, "point": {point.Spec.ID}})
				}, func(string) bool { return true }, "")
			}
			v.Viewer = <-viewerRead
			servePage(w, r, page, "point", v, code)
		}
	}
}

// isPointNotFound tells a point the repositories do not hold from an archive API the cluster does not serve, which
// answers NotFound too: the API server names the missing resource's kind in its details.
func isPointNotFound(err error) bool {
	var status apierrors.APIStatus
	return isObjectNotFound(err) && errors.As(err, &status) && status.Status().Details.Kind == archive.RecoveryPointResource
}

// pointGroup is the points of one data set in a list, newest first: one that exists links its page, one that no longer
// exists the list of its points.
type pointGroup struct {
	Cluster, Namespace, Name, Href, ScopeLabel string
	LinkHeading                                bool
	Points                                     []pointView
	More                                       *showMore
}

// PointGroups are the listed points by data set, of the data sets that exist or of those that no longer do, by cluster,
// namespace and name.
func (v fleetView) PointGroups(exist bool) []pointGroup {
	const preview = 3
	type groupKey struct{ cluster, namespace, name string }
	indices := make(map[groupKey]int)
	var groups []pointGroup
	for _, r := range v.Results {
		sets := r.listedDataSets()
		for j := range r.Points.Points {
			p := &r.Points.Points[j]
			if p.Spec.DataSet.Exists != exist {
				continue
			}
			key := groupKey{p.Cluster, p.Namespace, p.Spec.DataSet.Name}
			i, found := indices[key]
			if !found {
				i = len(groups)
				indices[key] = i
				groups = append(groups, pointGroup{
					Cluster: p.Cluster, Namespace: p.Namespace, Name: p.Spec.DataSet.Name,
					Href: p.SetHref(sets[p.Namespace+"/"+p.Spec.DataSet.Name]), ScopeLabel: v.LocationLabel(p.Cluster, p.Namespace),
				})
			}
			g := &groups[i]
			if v.DataSet != "" || len(g.Points) < preview {
				g.Points = append(g.Points, *p)
				continue
			}
			if g.More == nil {
				g.More = &showMore{Shown: preview, Total: preview, Noun: "recovery points", Href: pointsHref(g.Cluster, g.Namespace, g.Name)}
			}
			g.More.Total++
		}
	}
	listHref := pointsHref(v.Selected, v.Namespace, v.DataSet)
	for i := range groups {
		g := &groups[i]
		g.LinkHeading = g.Href != listHref && (g.More == nil || g.More.Href != g.Href)
	}
	slices.SortStableFunc(groups, func(a, b pointGroup) int {
		return cmp.Or(cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return groups
}

// PointCount says how many points the list shows.
func (v fleetView) PointCount() string {
	n := 0
	for _, r := range v.Results {
		n += len(r.Points.Points)
	}
	if n == 1 {
		return "1 recovery point"
	}
	return fmt.Sprintf("%d recovery points", n)
}
