package copier

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
)

// RecipientSource names the recipients a namespace's backups are encrypted to: the trust zone's escrow recipients and
// the namespace's own, which the cluster's broker derives from its restore master.
type RecipientSource interface {
	Recipients(ctx context.Context, namespace string) ([]string, error)
}

const (
	day = 24 * time.Hour
	// fetchers is how many versions of an archive bucket the copier reads ahead of the tar, at most: they are small (a
	// shipper's batch of a few seconds), so reading them one after the other would take longer than their window, and
	// a version waits in memory until the tar takes it
	fetchers = 4
	// windowsPerPass is how many arrival windows one pass copies at most, the newest first: the first pass of an
	// archive meets a backlog of its whole scan, which the next passes take step by step
	windowsPerPass = 4 * 96
)

// archive is an archive bucket with the clients of its source and of the copy the copier makes its points in.
type archive struct {
	*config.ArchiveBucket
	source       *s3.Client
	sourceBucket string
	remote       *s3.Client
	remoteBucket string
}

// archiveBucket copies an archive bucket (package archivebucket): every closed arrival window and every ended day's
// late versions that the copy it makes the points in does not hold yet, the newest first, each as one backup.
func (c *Copier) archiveBucket(ctx context.Context, s config.Source) (Result, error) {
	if c.Recipients == nil {
		return Result{}, errors.New("an archive bucket needs the broker's recipients")
	}
	source, err := c.Client(s.KeySite, s.Capture.Store)
	if err != nil {
		return Result{}, err
	}
	remote, err := c.Client(s.Made.Site.Name, s.Made.Store)
	if err != nil {
		return Result{}, err
	}
	a := archive{s.Archive, source, s.Capture.Store.Bucket, remote, s.Made.Store.Bucket}
	ds := s.DataSet
	now := c.now().UTC()
	scan := c.ScanDays
	if scan == 0 {
		scan = archivebucket.ScanDays
	}
	earliest := now.AddDate(0, 0, -scan).Truncate(archivebucket.Interval)
	// a window counts as closed one interval after it ended, when the shipper's uploads in it are listed
	cut := now.Truncate(archivebucket.Interval).Add(-archivebucket.Interval)
	used, done, err := c.archiveRuns(ctx, a, ds, earliest.Truncate(day), now)
	if err != nil {
		return Result{}, err
	}
	var windows, late []time.Time
	for w := cut.Add(-archivebucket.Interval); !w.Before(earliest); w = w.Add(-archivebucket.Interval) {
		if !done[archivebucket.ScopeWindow][w] {
			windows = append(windows, w)
		}
	}
	// a day's late backup once its last window closed
	for d := cut.Add(-day).Truncate(day); !d.Before(earliest.Truncate(day)); d = d.Add(-day) {
		if !done[archivebucket.ScopeLate][d] {
			late = append(late, d)
		}
	}
	if len(windows) == 0 && len(late) == 0 {
		return Result{}, nil
	}
	recipients, err := c.Recipients.Recipients(ctx, ds.Namespace)
	if err != nil {
		return Result{}, fmt.Errorf("the recipients of %s: %w", ds, err)
	}
	if _, err := repository.ParseRecipients(recipients); err != nil || len(recipients) < 2 {
		return Result{}, fmt.Errorf("the broker names no escrow and namespace recipients for %s", ds)
	}
	listing := archiveListing{source: source, bucket: a.sourceBucket, versions: map[string][]s3.Version{}}
	if listing.dirs, err = source.Prefixes(ctx, a.sourceBucket, a.Prefix); err != nil {
		return Result{}, fmt.Errorf("list %s: %w", a.sourceBucket, err)
	}
	// the backlog in bounded steps: at most windowsPerPass windows, the newest first; the next passes take the rest
	backlog := len(windows) - windowsPerPass
	if backlog > 0 {
		windows = windows[:windowsPerPass]
	}
	// A late day needs every date of its scan listed, the windows only their own days' and the days beside: while
	// windows are left for later passes, the late days wait, so that a backlog's pass lists only the dates its windows
	// need instead of the whole scan, whose listing would take the time the windows need.
	var deferredLate int
	if backlog > 0 {
		deferredLate, late = len(late), nil
	}
	need := map[time.Time]bool{}
	for _, w := range windows {
		for d := -1; d <= 1; d++ {
			need[w.Truncate(day).AddDate(0, 0, d)] = true
		}
	}
	listAll := len(late) > 0
	listing.late = map[time.Time][]s3.Version{}
	for _, d := range late {
		listing.late[d] = nil
	}
	listing.scan, listing.tomorrow = scan, now.Truncate(day).Add(day)
	res := Result{Deferred: max(backlog, 0) + deferredLate}
	var errs []error
	var mu sync.Mutex // res, errs and the runs used, between the object workers
	runs := runClaims{used: used, mu: &mu}
	type job struct {
		scope    archivebucket.Scope
		start    time.Time
		versions []s3.Version
	}
	// batches writes the backups on the object workers, each its own; a batch that its share of the pass no longer
	// has time for is deferred to the next pass
	batches := func(jobs []job) {
		each(len(jobs), c.objectWorkers(), func(i int) {
			j := jobs[i]
			if c.spent() {
				mu.Lock()
				res.Deferred++
				mu.Unlock()
				return
			}
			err := c.archiveBatch(ctx, source, a, ds, j.scope, j.start, j.versions, recipients, runs)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				res.Copied++
				return
			}
			res.Failed++
			c.Log.Warn("archive batch failed", "scope", j.scope, "start", j.start.Format(time.RFC3339), "error", err.Error())
			errs = append(errs, fmt.Errorf("%s %s: %w", j.scope, j.start.Format(time.RFC3339), err))
		})
	}
	// One sweep over the event dates, from tomorrow down to the scan before the oldest late day, lists each date once.
	// A window's backup takes its day's date and the two beside it, so a day's windows run once the date before it is
	// listed, and a date no later window needs leaves the listing; a late version is kept for its day as the date is
	// listed. The listing so holds three dates at a time, not the whole scan.
	byDay := map[time.Time][]time.Time{}
	for _, w := range windows {
		byDay[w.Truncate(day)] = append(byDay[w.Truncate(day)], w)
	}
	oldest := earliest.Truncate(day).AddDate(0, 0, -scan)
	for date := listing.tomorrow; !date.Before(oldest.AddDate(0, 0, -1)); date = date.Add(-day) {
		if c.spent() {
			// the dates left need not be listed: their windows and the late days wait for the next pass
			for d := date.Add(day); !d.Before(oldest.AddDate(0, 0, -1)); d = d.Add(-day) {
				res.Deferred += len(byDay[d])
			}
			res.Deferred += len(late)
			return res, errors.Join(errs...)
		}
		if !date.Before(oldest) && (listAll || need[date]) {
			if err := listing.list(ctx, date); err != nil {
				return res, errors.Join(append(errs, err)...)
			}
		}
		windowDay := date.Add(day)
		var jobs []job
		for _, w := range byDay[windowDay] {
			jobs = append(jobs, job{archivebucket.ScopeWindow, w, listing.window(w)})
		}
		batches(jobs)
		listing.forget(windowDay.Add(day))
	}
	var jobs []job
	for _, d := range late {
		jobs = append(jobs, job{archivebucket.ScopeLate, d, listing.late[d]})
	}
	batches(jobs)
	return res, errors.Join(errs...)
}

// runClaims hands out the runs of the remote bucket's backups, each once, between the object workers.
type runClaims struct {
	used map[string]bool
	mu   *sync.Mutex
}

// claim is the first unused run of a scope's start, now used, or "" when every one is.
func (r runClaims) claim(scope archivebucket.Scope, start time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, run := range archivebucket.Runs(scope, start) {
		if !r.used[run] {
			r.used[run] = true
			return run
		}
	}
	return ""
}

// archiveRuns lists the remote bucket's backups of the data set from the scan's first day on: every run that holds
// any object (used, since an attempt's parts cannot be replaced) and the windows and days whose backup is complete.
func (c *Copier) archiveRuns(ctx context.Context, a archive, ds repository.DataSet, from, now time.Time) (map[string]bool, map[archivebucket.Scope]map[time.Time]bool, error) {
	used := map[string]bool{}
	done := map[archivebucket.Scope]map[time.Time]bool{archivebucket.ScopeWindow: {}, archivebucket.ScopeLate: {}}
	for d := from; !d.After(now.Add(day)); d = d.Add(day) {
		prefix := ds.Prefix() + "backups/" + d.Format("2006/01/02/")
		objects, err := a.remote.List(ctx, a.remoteBucket, prefix)
		if err != nil {
			return nil, nil, fmt.Errorf("list %s: %w", a.remoteBucket, err)
		}
		for _, o := range objects {
			if run, _, ok := strings.Cut(strings.TrimPrefix(o.Key, prefix), "/"); ok {
				used[run] = true
			}
		}
		for _, b := range repository.Catalog(objects)[ds] {
			if scope, start := archivebucket.RunOf(b.Run); scope != "" {
				done[scope][start] = true
			}
		}
	}
	return used, done, nil
}

// archiveListing lists an archive bucket's versions by source and event date, each date once per pass: it holds the
// versions of the dates a window still needs (forget drops the others) and keeps the late versions of the late days as
// it lists them.
type archiveListing struct {
	source   *s3.Client
	bucket   string
	dirs     []string
	versions map[string][]s3.Version // date prefix => its versions, of the dates still needed
	// late day => the versions that arrived that day under a date of its scan outside its windows' (late) of the days
	// to copy, the scan's length and tomorrow, the newest date a late version may name
	late     map[time.Time][]s3.Version
	scan     int
	tomorrow time.Time
	// how many versions it holds
	held int
}

// listingHeld observes how many versions an archive listing holds after each date it lists (tests).
var listingHeld = func(int) {}

// list lists one date of every source directory, keeping its versions for the windows and its late ones for their day.
func (l *archiveListing) list(ctx context.Context, date time.Time) error {
	for _, dir := range l.dirs {
		prefix := archivebucket.DatePrefix(dir, date)
		v, err := l.source.ListVersions(ctx, l.bucket, prefix)
		if err != nil {
			return fmt.Errorf("list %s: %w", l.bucket, err)
		}
		l.versions[prefix] = v
		l.held += len(v)
		listingHeld(l.held)
		for _, version := range v {
			arrived := version.LastModified.UTC().Truncate(day)
			kept, wanted := l.late[arrived]
			if !wanted || version.DeleteMarker || archivebucket.InWindowScope(arrived, date) ||
				date.Before(arrived.AddDate(0, 0, -l.scan)) || date.After(l.tomorrow) {
				continue
			}
			l.late[arrived] = append(kept, version)
		}
	}
	return nil
}

// forget drops the versions of a date, which no window still to run needs.
func (l *archiveListing) forget(date time.Time) {
	for _, dir := range l.dirs {
		prefix := archivebucket.DatePrefix(dir, date)
		l.held -= len(l.versions[prefix])
		delete(l.versions, prefix)
	}
}

// arrivedIn keeps the versions that arrived in [from, to), no delete marker.
func arrivedIn(versions []s3.Version, from, to time.Time) []s3.Version {
	var out []s3.Version
	for _, v := range versions {
		if !v.DeleteMarker && !v.LastModified.Before(from) && v.LastModified.Before(to) {
			out = append(out, v)
		}
	}
	return out
}

// window is a window's versions: what arrived in it under the dates of its day, the day before and the day after, all
// three listed already.
func (l *archiveListing) window(w time.Time) []s3.Version {
	var out []s3.Version
	for _, dir := range l.dirs {
		for d := -1; d <= 1; d++ {
			out = append(out, arrivedIn(l.versions[archivebucket.DatePrefix(dir, w.Truncate(day).AddDate(0, 0, d))], w, w.Add(archivebucket.Interval))...)
		}
	}
	return out
}

// archiveBatch writes one backup: the versions as a tar, encrypted to the recipients, under the first unused run of its
// scope, its manifest last.
func (c *Copier) archiveBatch(ctx context.Context, source *s3.Client, a archive, ds repository.DataSet, scope archivebucket.Scope, start time.Time, versions []s3.Version, recipients []string, runs runClaims) error {
	for {
		run := runs.claim(scope, start)
		if run == "" {
			return errors.New("every run of it is used by a failed attempt")
		}
		err := c.archiveAttempt(ctx, source, a, ds, scope, start, run, versions, recipients)
		var taken *takenError
		if !errors.As(err, &taken) {
			return err
		}
		// an earlier attempt that the run listing did not show holds this run: its parts, encrypted afresh, never match,
		// and it stays a locked leftover without a manifest, which no reader counts; the batch takes the next run
		c.Log.Warn("archive run left to an earlier attempt's leftover", "scope", scope, "start", start.Format(time.RFC3339), "run", run, "error", err.Error())
	}
}

// archiveAttempt writes one attempt of a backup under its run: the tar of the versions, encrypted, and its manifest last.
func (c *Copier) archiveAttempt(ctx context.Context, source *s3.Client, a archive, ds repository.DataSet, scope archivebucket.Scope, start time.Time, run string, versions []s3.Version, recipients []string) error {
	versions = slices.Clone(versions)
	slices.SortFunc(versions, func(x, y s3.Version) int {
		if n := strings.Compare(x.Key, y.Key); n != 0 {
			return n
		}
		return x.LastModified.Compare(y.LastModified)
	})
	parsed, err := repository.ParseRecipients(recipients)
	if err != nil {
		return err
	}
	upload := func(ctx context.Context, name string, body []byte) error {
		key, err := ds.ObjectKey(run, name)
		if err != nil {
			return err
		}
		_, err = putOnce(ctx, a.remote, a.remoteBucket, key, body)
		return err
	}
	pr, pw := io.Pipe()
	written := make(chan int64, 1)
	go func() {
		size, err := archiveTar(ctx, source, a.sourceBucket, versions, pw)
		_ = pw.CloseWithError(err)
		written <- size
	}()
	payload, err := repository.Write(ctx, pr, parsed, upload, repository.PartSize, archivebucket.Format)
	_ = pr.CloseWithError(err)
	size := <-written
	if err != nil {
		return err
	}
	end := start.Add(archivebucket.Interval)
	if scope == archivebucket.ScopeLate {
		end = start.Add(day)
	}
	m := &repository.Manifest{
		Kind: archivebucket.Kind, DataSet: ds, Run: run, Tier: a.Tier, IntervalSeconds: int64(archivebucket.Interval / time.Second),
		Started: start, Finished: c.now().UTC(), Program: c.Program, Recipients: recipients, Payload: payload,
		Engine: map[string]string{"scope": string(scope), "from": start.Format(time.RFC3339), "to": end.Format(time.RFC3339)},
		Checks: map[string]string{"objects": strconv.Itoa(len(versions)), "bytes": strconv.FormatInt(size, 10)},
	}
	return repository.Commit(ctx, m, upload)
}

// archiveTar writes the versions into a tar, reading up to fetchers of them at once, and returns their bytes.
func archiveTar(ctx context.Context, source *s3.Client, bucket string, versions []s3.Version, w io.Writer) (int64, error) {
	type fetched struct {
		body []byte
		err  error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]chan fetched, len(versions))
	for i := range results {
		results[i] = make(chan fetched, 1)
	}
	slots := make(chan struct{}, fetchers)
	go func() {
		for i, v := range versions {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				results[i] <- fetched{err: ctx.Err()}
				continue
			}
			go func(ch chan fetched, v s3.Version) {
				body, err := source.GetVersion(ctx, bucket, v.Key, v.VersionID, v.Size+1)
				if err == nil && int64(len(body)) != v.Size {
					err = fmt.Errorf("a version holds %d bytes, its listing %d", len(body), v.Size)
				}
				ch <- fetched{body, err}
			}(results[i], v)
		}
	}()
	tw := archivebucket.NewWriter(w)
	var size int64
	for i, v := range versions {
		f := <-results[i]
		if f.err != nil {
			return size, fmt.Errorf("read a version of %s: %w", bucket, f.err)
		}
		e := archivebucket.Entry{Key: v.Key, Version: v.VersionID, Size: v.Size, Modified: v.LastModified}
		if err := tw.Add(e, bytes.NewReader(f.body)); err != nil {
			return size, err
		}
		size += v.Size
		// its slot frees only now that the tar holds it: at most fetchers bodies wait while the upload lags
		<-slots
	}
	return size, tw.Close()
}
