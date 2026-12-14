// Package offline holds the commands that work with nothing but the backups' buckets, a provider key and the escrowed
// key, so that a person restores without the platform: status lists what a repository holds, restore fetches and decrypts a
// backup into a directory. They need no cluster, VPN, forge, sign-in or secret store: the bucket is the catalog, and each
// backup's manifest says what it is.
package offline

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"filippo.io/age"

	"github.com/Yoink-Backup/yoink/internal/archivebucket"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/runtimebundle"
	"github.com/Yoink-Backup/yoink/internal/store"
)

// Usage lists the offline commands.
const Usage = `  --offline stage-runtime --layout <dir> [--layout <fallback>] --digest sha256:<manifest> --platform linux/<arch> --stage-in <private-parent> [--format layout|oci-archive]
                                                       print the path of the first complete verified local copy
  --offline verify-runtime --layout <dir> --digest sha256:<manifest> --platform linux/<arch>
                                                             verify the bytes of a recovered procedure image
  --offline fetch-bundle (--cluster <cluster> | --bundle bundles/<cluster>/<time>/) --to <empty dir> [--digest sha256:<bundle.json>] <recovery stores>
                                                             fetch a recovery bundle (the program and every runtime image) and verify it
  --offline verify-bundle --bundle <dir> [--digest sha256:<bundle.json>]
                                                             verify a recovery bundle's binary and images
  --offline status  --bucket <region>/<bucket> ...           what the buckets hold: every data set's newest backup
  --offline restore <namespace>/<data set> --bucket <region>/<bucket> ... (--to <dir> | --verify-only) [--at <time> | --run <run>] [--since <time>] [--cluster <cluster>]
                                                             fetch a backup, check it against its manifest, decrypt it
                                                             with the escrowed key, then write it into <dir> or discard the verified plaintext
  --offline replay <point>.tar --in <private dir> [--catalog <declarations>] [--bundle <OCI layout>] ...
                   [--bind <binding>=<file>] [--value <binding>=<value>] [--config-map|--secret <name>=<dir>] [--keep]
                   [--action restore|verify|<extra action>] [--set <parameter>=<JSON list>]...
                                                             run a restored point's restore and verify steps (or --action) here, each in
                                                             its runtime's image (podman or docker), into the target
                                                             profile's services or an existing target; report.json records it
  --offline switchover plan --plan <file>... [--json] [--bind <binding>=<dir>]... [--point <cluster-state point>.tar]
                   [--identity <file>] [--catalog <declarations>] [--worker <Linux yoink>] [--engine podman|docker]
                                                             the review document of a cluster switchover: its steps, confirmations,
                                                             bindings and every problem that keeps it from running
  --offline switchover run|rollback|retire|discard --plan <file>... --in <private dir> [--until <phase>] [--bind <binding>=<dir>]...
                   [--confirm <phase>.<step>=<phrase>]... [--resolve <phase>.<step>=done|redo] [--bundle <OCI layout>]...
                   [--engine podman|docker] [--worker <Linux yoink>] [--catalog <declarations>] [--identity <file>]
                   [--point <namespace>/<data set>=<point>.tar]... [--lease-namespace <ns>] [--lease-duration <duration>]
                   [--accept-plan-change] [--keep-going]
                                                             run the plan's phases (resuming the run in --in), take back what ran, remove the source or discard the target
  --offline switchover abandon --plan <file>... --in <run dir> [--bind <binding>=<dir>]... [--lease-namespace <ns>] [--leave-effects]
                                                             give up a run that cannot go on: give back its leases and close it
  --offline switchover release-lease --plan <file>... --in <run dir> [--bind <binding>=<dir>]... [--lease-namespace <ns>]
  --offline switchover release-lease --run <run ID> --bind <binding>=<dir>... [--lease-namespace <ns>]
                                                             give back a run's leases and leave the run open; --run for a run
                                                             whose directory is gone, in the clusters of the API bindings given
  --offline switchover rerun --plan <file>... --in <run dir> [--until <phase>] [--bind <binding>=<dir>]... [--confirm rerun=<phrase>]...
                   [--engine podman|docker] [--worker <Linux yoink>] [--catalog <declarations>] [--identity <file>]
                   [--lease-namespace <ns>] [--lease-duration <duration>] [--accept-plan-change] [--keep-going]
                                                             repeat a fresh run's phases after provision on the drill target it built: undo
                                                             the last attempt's actions, reset the held stores, restore them again
  --offline switchover status --in <run dir> [--json]        the run's journal

  --offline plan-retention <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
                           --tier <tier> --catalog <Kubernetes List.json> --journal <sealed-points.json>
  --offline plan-drill <namespace>/<data set> --cluster <cluster> --dataset-uid <uid> --cutoff <RFC3339>
                       --receipt <signed.json> --history <json> --history-key <PEM> --select latest [--select oldest]
  --offline audit-versions --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
                           --receipt <signed lock requirements> --audit-key <PEM> --objects <versions.json>
  --offline archive-recall --point-digest <sha256> --inventory <signed sites> --inventory-key <PEM> --data-site <id>
                           --receipt <signed recall policy> --recall-key <PEM> --objects <versions.json> [--request-days <days>]

  --offline restore-set --set <envelope> --set-id <id> --set-key <PEM> --evidence <cut receipt>
                        --member <cluster/namespace/name> ... --to <private-parent> <recovery stores> [--kit-archives]

  --offline verify-asset --asset <file> --approval <envelope> --role <role> --platform <os/arch> --trusted-key <PEM>

  Use --point <signed.json> --point-key <PEM> to recover an exact authenticated run from retained site-local versions.
  Use --inventory <signed.json> --inventory-key <PEM> to search every active and retired store in a recovery inventory.
  Use --restore-request <stored Restore.json> --history <history.json> --receipt <signed history> --history-key <PEM>
  to select the point of the original registered DataSet in restore or restore-set.
  Use --point-id <sha256:digest> to match the requested signed point or set while searching available sites.
  With a signed point or set, --data-site <inventory ID> qualifies a single repository without peer fallback.
  A trusted --store <profile.json> names a store of any driver and its reader profile in place of --bucket.
  A --bucket <region>/<bucket> is read at the region's --region-endpoint <region>=<base URL> through its --driver
  <region>=<driver> (s3, the default, azureBlob or gcs; add --s3-path-style for an s3 store that addresses buckets by
  path, --account-key <region> for an azureBlob store read with its storage account's key).
  A point's files (its chunks) and a bucket data set's objects lie in its region's objects repository, named with
  --object-bucket <region>/<bucket> beside that region's --bucket.

  The object storage key comes from AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or an Azure client identity from
  AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET or AZURE_FEDERATED_TOKEN_FILE, else it is asked for; the escrowed key
  from --identity <file>, else it is asked for without echo. Neither is printed or written anywhere. The program uses the
  key as it is; buckets that need different keys are named with a --store profile each.`

// Env is what the offline commands need from outside: tests replace it.
type Env struct {
	In      io.Reader
	Out     io.Writer
	Err     io.Writer
	Now     func() time.Time
	Version string
	// Open opens a bucket of any backend through its driver (backend.Open, also when nil); Secret asks a question
	// without echo.
	Open   func(backend.Spec, store.Credentials) (store.Store, error)
	Secret func(prompt string) (string, error)
	Getenv func(string) string
}

type stringList []string

func (b *stringList) String() string     { return strings.Join(*b, ",") }
func (b *stringList) Set(v string) error { *b = append(*b, v); return nil }

// location is one repository: its region and bucket, and the objects repository (r60) of the same region,
// where the objects that bucket and object-set runs reference lie (--object-bucket), empty when it was not named.
type location struct{ region, bucket, origin, objects string }

func parseLocations(bs, objects []string) ([]location, error) {
	if len(bs) == 0 {
		return nil, errors.New("name at least one --bucket <region>/<bucket>")
	}
	out := make([]location, 0, len(bs))
	for _, b := range bs {
		region, bucket, ok := strings.Cut(b, "/")
		if !ok || region == "" || bucket == "" || strings.ContainsAny(bucket, "/@") {
			return nil, fmt.Errorf("--bucket %q is no <region>/<bucket>, e.g. region-a/<bucket>", b)
		}
		out = append(out, location{region: region, bucket: bucket})
	}
	named := map[string]bool{}
	for _, o := range objects {
		region, rest, ok := strings.Cut(o, "/")
		bucket, _, _ := strings.Cut(rest, "@")
		if !ok || region == "" || bucket == "" || named[region] {
			return nil, fmt.Errorf("--object-bucket %q is no <region>/<bucket>, once per region", o)
		}
		named[region] = true
		found := false
		for i := range out {
			if out[i].region == region {
				out[i].objects, found = bucket, true
			}
		}
		if !found {
			return nil, fmt.Errorf("--object-bucket names the region %s, which no --bucket does", region)
		}
	}
	return out, nil
}

func (e *Env) credentials() (store.Credentials, error) {
	c, ok, err := backend.EnvCredentials(e.Getenv)
	if err != nil || ok {
		return c, err
	}
	if c.AccessKey == "" {
		if c.AccessKey, err = e.Secret("object storage access key: "); err != nil {
			return c, err
		}
	}
	if c.SecretKey == "" {
		if c.SecretKey, err = e.Secret("object storage secret key: "); err != nil {
			return c, err
		}
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return c, errors.New("no object storage key was given")
	}
	return c, nil
}

// Main runs one offline command (args[0]) and returns its exit code: 0 done, 1 failed, 2 usage.
func Main(ctx context.Context, args []string, e *Env) int {
	if len(args) == 0 {
		fmt.Fprintln(e.Err, Usage)
		return 2
	}
	var err error
	switch args[0] {
	case "plan-retention":
		err = e.planRetention(args[1:])
	case "plan-drill":
		err = e.planDrill(args[1:])
	case "audit-versions":
		err = e.auditVersions(ctx, args[1:])
	case "archive-recall":
		err = e.archiveRecall(ctx, args[1:])
	case "restore-set":
		err = e.restoreSet(ctx, args[1:])
	case "verify-asset":
		err = e.verifyAsset(ctx, args[1:])
	case "status":
		err = e.status(ctx, args[1:])
	case "verify-runtime", "stage-runtime":
		err = e.runtime(ctx, args[0], args[1:])
	case "verify-bundle":
		err = e.verifyBundle(ctx, args[1:])
	case "fetch-bundle":
		err = e.fetchBundle(ctx, args[1:])
	case "restore":
		err = e.restore(ctx, args[1:])
	case "replay":
		err = e.replayPoint(ctx, args[1:])
	case "switchover":
		err = e.switchoverCommand(ctx, args[1:])
	default:
		fmt.Fprintf(e.Err, "yoink: %q does not work offline\n%s\n", args[0], Usage)
		return 2
	}
	var usage usageError
	switch {
	case errors.As(err, &usage):
		fmt.Fprintf(e.Err, "yoink: %v\n%s\n", err, Usage)
		return 2
	case err != nil:
		fmt.Fprintf(e.Err, "yoink: %v\n", err)
		return 1
	}
	return 0
}

type usageError struct{ error }

func (e *Env) runtime(ctx context.Context, command string, args []string) error {
	fs := flagset.New(command, flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var layouts stringList
	fs.Var(&layouts, "layout", "recovered OCI layout directory (repeatable for ordered staging fallbacks)")
	digest := fs.String("digest", "", "expected platform-specific image manifest SHA-256 digest")
	platform := fs.String("platform", "", "expected Linux OS/architecture and optional variant")
	var parent, format string
	if command == "stage-runtime" {
		fs.StringVar(&parent, "stage-in", "", "existing private scratch directory for verified output")
		fs.StringVar(&format, "format", "layout", "write a layout directory or an oci-archive for a recovery guest")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || len(layouts) == 0 || *digest == "" || *platform == "" {
		return usageError{fmt.Errorf("%s needs --layout, --digest and --platform", command)}
	}
	if command == "verify-runtime" {
		if len(layouts) != 1 {
			return usageError{errors.New("verify-runtime takes one --layout")}
		}
		count, err := runtimebundle.Verify(ctx, layouts[0], *digest, *platform)
		if err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "verified runtime image %s for %s (%d layers)\n", *digest, *platform, count)
		return nil
	}
	if parent == "" {
		return usageError{errors.New("stage-runtime needs --stage-in")}
	}
	stage := runtimebundle.Stage
	switch format {
	case "layout":
	case "oci-archive":
		stage = runtimebundle.StageArchive
	default:
		return usageError{errors.New("stage-runtime format must be layout or oci-archive")}
	}
	for i, layout := range layouts {
		if err := ctx.Err(); err != nil {
			return err
		}
		dir, err := stage(ctx, layout, *digest, *platform, parent)
		if err != nil {
			fmt.Fprintf(e.Err, "runtime source %d: %v\n", i+1, err)
			continue
		}
		fmt.Fprintf(e.Err, "selected runtime source %d\n", i+1)
		if _, err := fmt.Fprintln(e.Out, dir); err != nil {
			return errors.Join(err, os.RemoveAll(dir))
		}
		return nil
	}
	return errors.New("none of the runtime sources supplied the complete pinned image")
}

func (e *Env) status(ctx context.Context, args []string) error {
	fs := flagset.New("status", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var locationsSpec storeOptions
	locationsSpec.flags(fs)
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError{errors.New("invalid offline status arguments")}
	}
	locations, err := e.sites(locationsSpec)
	if err != nil {
		return err
	}
	now := e.Now()
	w := tabwriter.NewWriter(e.Out, 0, 4, 2, ' ', 0)
	header := "DATA SET\tCLUSTER\tREGION\tBUCKET\tNEWEST\tAGE\tBACKUPS\tSIZE"
	if len(locationsSpec.files) > 0 || locationsSpec.inventory != "" {
		header += "\tENDPOINT"
	}
	fmt.Fprintln(w, header)
	failed := 0
	for _, l := range locations {
		objects, err := l.list(ctx, "")
		if err != nil {
			fmt.Fprintf(e.Err, "yoink: %s: %v\n", l, err)
			failed++
			continue
		}
		catalog := repository.Catalog(objects)
		sets := make([]repository.DataSet, 0, len(catalog))
		for d := range catalog {
			sets = append(sets, d)
		}
		sort.Slice(sets, func(i, j int) bool { return sets[i].Prefix() < sets[j].Prefix() })
		for _, d := range sets {
			backups := catalog[d]
			newest, _ := repository.Newest(backups, time.Time{})
			var size int64
			for _, b := range backups {
				size += b.Size
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s", d, d.Cluster, l.region, l.bucket,
				newest.Time.Format(time.RFC3339), now.Sub(newest.Time).Round(time.Minute), len(backups), bytesText(size))
			if len(locationsSpec.files) > 0 || locationsSpec.inventory != "" {
				fmt.Fprintf(w, "\t%s", l.origin)
			}
			fmt.Fprintln(w)
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d buckets could not be listed", failed, len(locations))
	}
	return nil
}

func bytesText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// extensions name the file of a payload format, so the engine's tool takes it.
var extensions = map[string]string{repository.PointArchive: ".tar", archivebucket.Format: ".tar"}

func (e *Env) restore(ctx context.Context, args []string) error {
	fs := flagset.New("restore", flag.ContinueOnError)
	fs.SetOutput(e.Err)
	var locationsSpec storeOptions
	locationsSpec.flags(fs)
	locationsSpec.dataSiteFlag(fs)
	to := fs.String("to", "", "the directory the backup is written into; it must exist, on an encrypted disk")
	verifyOnly := fs.Bool("verify-only", false, "read, decrypt and verify the complete payload and indexed objects without writing plaintext")
	at := fs.String("at", "latest", "latest, or an RFC 3339 time: the newest backup at or before it")
	run := fs.String("run", "", "restore exactly this run ID")
	sinceAt := fs.String("since", "", "an RFC 3339 time: restore every point from it on, oldest first, up to --at, each checked to continue the one before it when its data set's points are deltas")
	cluster := fs.String("cluster", "", "the cluster whose backup is restored, when the bucket holds the data set of several")
	identity := fs.String("identity", "", "a file with the escrowed key (AGE-SECRET-KEY-1…); without it and --master the key is asked for")
	master := fs.String("master", "", "a file with the cluster's restore master, which derives the key of the data set's namespace; instead of --identity")
	selected := pointPinFlags(fs)
	pointFile := fs.String("point", "", "signed repository point to restore by exact manifest checksum")
	var pointKeys stringList
	fs.Var(&pointKeys, "point-key", "independent public key authorized to attest repository points (repeatable)")
	target, rest := positional(fs, args)
	if err := fs.Parse(rest); err != nil || fs.NArg() > 0 || (*to != "") == *verifyOnly || !locationsSpec.present() {
		return usageError{errors.New("restore needs <namespace>/<data set>, recovery stores and either --to or --verify-only")}
	}
	if *identity != "" && *master != "" {
		return usageError{errors.New("choose either --identity or --master")}
	}
	keys := decryptKeys{identity: *identity, master: *master}
	source, err := selected.resolveRequest()
	if err != nil {
		return err
	}
	if source.Cluster != "" {
		if (target != "" && target != source.String()) || (*cluster != "" && *cluster != source.Cluster) {
			return errors.New("explicit restore target differs from the bound request")
		}
		target, *cluster = source.String(), source.Cluster
	}
	namespace, name, ok := strings.Cut(target, "/")
	if !ok {
		return usageError{fmt.Errorf("%q is no <namespace>/<data set>", target)}
	}
	var when time.Time
	if *at != "latest" {
		t, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return usageError{fmt.Errorf("--at %q is neither latest nor an RFC 3339 time", *at)}
		}
		when = t.UTC()
	}
	if *run != "" {
		if _, err := repository.RunTime(*run); err != nil {
			return usageError{err}
		}
		if *at != "latest" {
			return usageError{errors.New("choose either --at or --run")}
		}
	}
	var from time.Time
	if *sinceAt != "" {
		t, err := time.Parse(time.RFC3339, *sinceAt)
		if err != nil {
			return usageError{fmt.Errorf("--since %q is no RFC 3339 time", *sinceAt)}
		}
		if *run != "" || *pointFile != "" || selected.id != "" {
			return usageError{errors.New("--since restores a range of points: choose it or one point")}
		}
		from = t.UTC()
		if *at != "latest" && from.After(when) {
			return usageError{errors.New("--since must be at or before --at")}
		}
	}
	if !*verifyOnly {
		if info, err := os.Stat(*to); err != nil || !info.IsDir() {
			return fmt.Errorf("--to %s is no directory", *to)
		}
	}
	if locationsSpec.dataSite != "" && *pointFile == "" {
		return usageError{errors.New("--data-site requires an exact signed --point")}
	}
	if selected.siteRequired && locationsSpec.dataSite == "" {
		return usageError{errors.New("a restore test selection needs its --data-site")}
	}
	attestation, err := readPointSelection(*pointFile, pointKeys, namespace, name, *cluster, *run, when, selected.id)
	if err != nil {
		return err
	}
	locations, err := e.sites(locationsSpec)
	if err != nil {
		return err
	}
	if !from.IsZero() {
		return e.restoreSince(ctx, locations, namespace, name, *cluster, from, when, *to, keys)
	}
	var point selectedPoint
	if attestation != nil {
		point, err = e.readAttested(ctx, locations, *attestation)
	} else {
		var copies []pointCopy
		copies, err = e.selectCopies(ctx, locations, namespace, name, *cluster, *run, when)
		if err == nil {
			point, err = e.readPoint(ctx, copies)
		}
	}
	if err != nil {
		return err
	}
	id, err := e.pointIdentity(keys, point.manifest.DataSet)
	if err != nil {
		return err
	}
	return e.restorePoint(ctx, point, *to, id)
}

// restorePoint writes one selected point from the first of its copies that reads whole.
func (e *Env) restorePoint(ctx context.Context, point selectedPoint, to string, id *age.X25519Identity) error {
	m := point.manifest
	if !contains(m.Recipients, id.Recipient().String()) {
		return fmt.Errorf("run %s is not encrypted to this key (%s); its recipients: %s", m.Run,
			repository.Fingerprint(id.Recipient().String()), fingerprints(m.Recipients))
	}
	if point.attested {
		return e.restoreCopy(ctx, point.copies[0], point, to, id)
	}
	var err error
	for _, c := range point.copies {
		if err = e.restoreCopy(ctx, c, point, to, id); err == nil {
			return nil
		}
		fmt.Fprintf(e.Err, "yoink: run %s from %s: %v\n", m.Run, c.location, err)
		var local *os.PathError
		if ctx.Err() != nil || errors.As(err, &local) {
			return err
		}
	}
	return fmt.Errorf("no readable copy of run %s: %w", m.Run, err)
}

// restoreSince writes every point of a data set from a time on (up to until, when set), oldest first. When its points
// are deltas (repository.Chain), each must start where the one before it ends, the first where the newest point before
// the range ends: a gap or an overlap fails before anything is written.
func (e *Env) restoreSince(ctx context.Context, locations []site, namespace, name, cluster string, from, until time.Time, to string, keys decryptKeys) error {
	runs, err := e.catalogRuns(ctx, locations, namespace, name, cluster)
	if err != nil {
		return err
	}
	start := sort.Search(len(runs), func(i int) bool { return !runs[i][0].backup.Time.Before(from) })
	var points []selectedPoint
	for _, copies := range runs[start:] {
		if !until.IsZero() && copies[0].backup.Time.After(until) {
			break
		}
		point, err := e.readPoint(ctx, copies)
		if err != nil {
			return err
		}
		points = append(points, point)
	}
	if len(points) == 0 {
		return fmt.Errorf("no complete backup of %s/%s from %s on in the reachable repositories", namespace, name, from.Format(time.RFC3339))
	}
	var previous *selectedPoint
	if _, chained := repository.ChainOf(points[0].manifest); chained && start > 0 {
		before, err := e.readPoint(ctx, runs[start-1])
		if err != nil {
			return err
		}
		previous = &before
	}
	for i := range points {
		if err := continues(previous, points[i]); err != nil {
			return err
		}
		previous = &points[i]
	}
	id, err := e.pointIdentity(keys, points[0].manifest.DataSet)
	if err != nil {
		return err
	}
	for _, point := range points {
		if err := e.restorePoint(ctx, point, to, id); err != nil {
			return err
		}
	}
	return nil
}

// continues checks that a delta point starts where the point before it ends; the first point of the chain the
// repository holds, with no chained point before it (the chain's first, or the oldest a retention kept), starts where
// its capture said. A point that records no chain continues anything.
func continues(previous *selectedPoint, point selectedPoint) error {
	chain, ok := repository.ChainOf(point.manifest)
	if !ok || previous == nil {
		return nil
	}
	prev, chained := repository.ChainOf(previous.manifest)
	if !chained {
		// a point of an earlier procedure, before the chain began
		return nil
	}
	end := prev.To
	if chain.From != end {
		name := func(w string) string {
			if w == "" {
				return "the beginning"
			}
			return w
		}
		return fmt.Errorf("run %s starts at %s, but the point before it ends at %s: a gap or an overlap in the chain", point.manifest.Run, name(chain.From), name(end))
	}
	return nil
}

func (e *Env) restoreCopy(ctx context.Context, c pointCopy, point selectedPoint, to string, id *age.X25519Identity) error {
	m := point.manifest
	if _, ok := extensions[m.Payload.Format]; !ok {
		return fmt.Errorf("run %s holds the earlier engine's payload format %s, which is retired with it: only procedure points and archive buckets are restored", m.Run, m.Payload.Format)
	}
	if len(m.References) > 0 && m.Payload.Format != repository.PointArchive {
		return errors.New("cannot verify referenced objects of an unsupported payload format")
	}
	get := repository.BucketGetter(c.repo, c.backup)
	sites := pointSites{c}
	from := c.location.String()
	if point.attested {
		sites = point.copies
		from = fmt.Sprintf("%d signed-point recovery sites", len(sites))
		get = point.retainedPayload(c.backup.Dir)
	}
	// An empty destination selects the memory-only verification path.
	if to == "" {
		if len(sites) == 1 {
			from = sites[0].location.String()
		}
		if m.Payload.Format == archivebucket.Format {
			if err := e.verifyArchive(m, func(w io.Writer) error { return repository.Fetch(ctx, get, m, w, id) }); err != nil {
				return err
			}
		} else if m.Payload.Format == repository.PointArchive && (len(m.References) > 0 || m.Checks[repository.ChunksCheck] != "") {
			if err := verifyPoint(ctx, get, sites, m, id); err != nil {
				return err
			}
		} else if err := repository.Fetch(ctx, get, m, io.Discard, id); err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "verified %s of %s from %s, run %s (%s)\n", m.Payload.Format, m.DataSet.Prefix(), from, m.Run, bytesText(m.Payload.Size))
		return nil
	}
	fmt.Fprintf(e.Out, "restoring %s of %s from %s, run %s, %d parts, encrypted to key %s\n",
		m.Kind, m.DataSet.Prefix(), from, m.Run, len(m.Payload.Parts), repository.Fingerprint(id.Recipient().String()))
	base := filepath.Join(to, restoreFilePrefix(m.DataSet.Cluster, m.DataSet.String())+m.Run)
	path := base + extensions[m.Payload.Format]
	// the payload first and the manifest's copy only after it: a restore that fails leaves nothing behind, so the
	// same command can run again into the same directory
	write := func(w io.Writer) error { return repository.Fetch(ctx, get, m, w, id) }
	if m.Payload.Format == repository.PointArchive && (len(m.References) > 0 || m.Checks[repository.ChunksCheck] != "") {
		var err error
		if _, err = pointChunks(ctx, get, m, id); err != nil {
			return err
		}
		write = func(w io.Writer) error { return expandPoint(ctx, get, sites, m, w, id) }
	}
	if err := fetchFile(ctx, path, write); err != nil {
		return err
	}
	if err := fetchFile(ctx, base+".manifest.json", func(w io.Writer) error { _, err := w.Write(point.data); return err }); err != nil {
		_ = os.Remove(path)
		return err
	}
	if m.Payload.Format == archivebucket.Format {
		err := e.verifyArchive(m, func(w io.Writer) error {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(w, f)
			return err
		})
		if err != nil {
			_ = os.Remove(path)
			_ = os.Remove(base + ".manifest.json")
			return err
		}
	}
	// The index or archive is removed if a referenced object fails. Report the
	// completed files and extraction instructions only after the whole copy succeeds.
	var result strings.Builder
	fmt.Fprintf(&result, "wrote %s (%s, checked against its manifest)\n", path, bytesText(m.Payload.Size))
	switch m.Payload.Format {
	case archivebucket.Format:
		fmt.Fprintf(&result, "next: extract %s; each entry is one version of the archive bucket's object at its key, its version ID in the"+
			" PAX record %s, and a key may appear once per version\n", path, archivebucket.VersionRecord)
	case repository.PointArchive:
		fmt.Fprintf(&result, "next: extract %s; point/ holds the captured files, catalog.json the frozen procedure whose restore and verify"+
			" steps read them, evidence.json what each capture step reported\n", path)
	}
	fmt.Fprint(e.Out, result.String())
	return nil
}

// verifyArchive reads an archive bucket backup's tar from fill and counts its versions against its manifest's check, so
// a restore that is not the whole backup fails; it prints the count, never a key.
func (e *Env) verifyArchive(m *repository.Manifest, fill func(io.Writer) error) error {
	pr, pw := io.Pipe()
	filled := make(chan error, 1)
	go func() {
		err := fill(pw)
		_ = pw.CloseWithError(err)
		filled <- err
	}()
	n, size, err := archivebucket.Read(pr, func(_ archivebucket.Entry, body io.Reader) error {
		_, err := io.Copy(io.Discard, body)
		return err
	})
	if err == nil {
		// the rest after the tar's end, so that the payload's own check at its end runs
		_, err = io.Copy(io.Discard, pr)
	}
	_ = pr.CloseWithError(err)
	if fillErr := <-filled; fillErr != nil {
		return fillErr
	}
	if err != nil {
		return fmt.Errorf("the archive bucket's tar: %w", err)
	}
	if want := m.Checks["objects"]; want != strconv.Itoa(n) {
		return fmt.Errorf("the backup holds %d versions of the archive bucket, its manifest says %s", n, want)
	}
	fmt.Fprintf(e.Out, "%d versions of the archive bucket (%s), as the manifest says\n", n, bytesText(size))
	return nil
}

// decryptKeys names the key a restore decrypts with: the escrowed key's file, or the restore master's file of the
// point's cluster, which derives the key of the point's namespace as the cluster's broker does. With neither, the
// escrowed key is asked for.
type decryptKeys struct {
	identity, master string
}

// pointIdentity is the key that decrypts the data set's points.
func (e *Env) pointIdentity(k decryptKeys, ds repository.DataSet) (*age.X25519Identity, error) {
	if k.master == "" {
		return e.escrow(k.identity)
	}
	data, err := os.ReadFile(k.master)
	if err != nil {
		return nil, err
	}
	return repository.NamespaceIdentity([]byte(strings.TrimSpace(string(data))), ds.Cluster, ds.Namespace)
}

func (e *Env) escrow(path string) (*age.X25519Identity, error) {
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		return repository.ReadIdentity(string(data))
	}
	text, err := e.Secret("escrowed key (AGE-SECRET-KEY-1…): ")
	if err != nil {
		return nil, err
	}
	return repository.ReadIdentity(text)
}

func restoreFilePrefix(cluster, dataSet string) string {
	return cluster + "-" + strings.ReplaceAll(dataSet, "/", "-") + "-"
}

// fetchFile creates path, readable only by its owner and never over an existing file, and fills it with write; on any
// failure the file is removed again.
func fetchFile(ctx context.Context, path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = write(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func fingerprints(rs []string) string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, repository.Fingerprint(r))
	}
	return strings.Join(out, ", ")
}

// positional takes the first argument that is no option (or an option's value) out of args. fs says which options
// take a value: a boolean one takes none, so the argument after it is not its value. After "--" every argument is
// positional.
func positional(fs *flag.FlagSet, args []string) (string, []string) {
	var first string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			after := args[i+1:]
			if first == "" && len(after) > 0 {
				first, after = after[0], after[1:]
			}
			if len(after) > 0 {
				rest = append(append(rest, "--"), after...)
			}
			break
		}
		if len(a) > 1 && strings.HasPrefix(a, "-") {
			rest = append(rest, a)
			if !strings.Contains(a, "=") && !booleanOption(fs, a) && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if first == "" {
			first = a
			continue
		}
		rest = append(rest, a)
	}
	return first, rest
}

// booleanOption reports whether the option a names is one of fs's that takes no value.
func booleanOption(fs *flag.FlagSet, a string) bool {
	f := fs.Lookup(strings.TrimLeft(a, "-"))
	if f == nil {
		return false
	}
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return ok && b.IsBoolFlag()
}
