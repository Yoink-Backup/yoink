package serve

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archivedrill"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/pointdrill"
	"github.com/Yoink-Backup/yoink/internal/reader"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/validate"
)

// metricsServer serves a registry on addr until ctx ends, in the background, and the further GET routes given.
func metricsServer(ctx context.Context, addr string, reg *metrics.Registry, log *slog.Logger, routes map[string]http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", reg.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	for path, h := range routes {
		mux.Handle("GET "+path, h)
	}
	go func() {
		if err := Serve(ctx, &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}, ln, StopDelay, 5*time.Second); err != nil {
			log.Error("metrics server", "error", err.Error())
		}
	}()
	return nil
}

// eventRecorder records Events through the API server as component, until stop.
func eventRecorder(client kubernetes.Interface, component string) (recorder record.EventRecorder, stop func()) {
	events := record.NewBroadcaster()
	events.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: client.CoreV1().Events("")})
	return events.NewRecorder(scheme.Scheme, corev1.EventSource{Component: component}), events.Shutdown
}

func runCopier(ctx context.Context, args []string, out io.Writer, log *slog.Logger, version string) error {
	fs := flagset.New("copier", flag.ContinueOnError)
	path := fs.String("config", "/etc/yoink/platform.json", "the cluster's part of the placement")
	keyDir := fs.String("key-dir", "/etc/yoink/copier", "the copier's keys: per site (each site of a plan, an archive bucket's sourceSite) a directory <site> with the files access_key and secret_key")
	brokerURL := fs.String("broker", "", "the broker's address, which names the archive buckets' recipients; needed with them")
	tokenFile := fs.String("token-file", "/var/run/secrets/backup-broker/token", "the copier's projected token of the broker's audience")
	budget := fs.Duration("budget", 0, "how long the pass may start work, from its start (0: no limit); each part of it gets an equal share of the time left, and what it leaves is the next pass's. Set it below the Job's deadline by the longest object's copy, so a pass ends by itself")
	workers := fs.Int("object-workers", copier.DefaultObjectWorkers, "how many objects the copier seals at once; each holds about twice the part size in memory")
	copies := fs.Int("copy-workers", copier.DefaultCopyWorkers, "how many stored objects the copier streams into their copies at once; each holds a transfer buffer only")
	check := fs.String("check-placement", "", "a dry run: read the placement from this file of the cluster's rendered manifests instead of the API server, print the planned work per site and write nothing; it fails when a plan or a source cannot be followed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("copier takes no positional arguments")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	p, err := config.Load(*path)
	if err != nil {
		return err
	}
	if *check != "" {
		pl, err := renderedPlacement(*check, p)
		if err != nil {
			return err
		}
		return copier.Check(p, pl, out)
	}
	pl, err := readPlacement(ctx, p)
	if err != nil {
		return err
	}
	c := &copier.Copier{Platform: p, Placement: pl, Store: openStore(*keyDir), Log: log, Program: version, ObjectWorkers: *workers, CopyWorkers: *copies}
	if *budget > 0 {
		c.Deadline = time.Now().Add(*budget)
	}
	if len(p.ArchiveBuckets) > 0 || len(p.SnapshotRepositories) > 0 {
		if *brokerURL == "" {
			return errors.New("the archive buckets' and snapshot repositories' copy needs --broker, which names their recipients")
		}
		c.Recipients = &broker.RecipientsClient{URL: *brokerURL, TokenFile: *tokenFile, HTTP: &http.Client{Timeout: 30 * time.Second}}
	}
	res, err := c.Once(ctx)
	log.Info("copied", "copied", res.Copied, "present", res.Present, "waiting", res.Waiting, "failed", res.Failed, "deferred", res.Deferred, "unplanned", res.Unplanned)
	return err
}

// readPlacement reads the administrator's placement through the API server.
func readPlacement(ctx context.Context, p config.Platform) (placement.Placement, error) {
	_, dyn, err := inCluster()
	if err != nil {
		return placement.Placement{}, err
	}
	return placement.Read(ctx, dyn, p.Options())
}

// renderedPlacement reads the placement from a file of rendered manifests: a stream of YAML or JSON documents, each an
// object or a list of them.
func renderedPlacement(path string, p config.Platform) (placement.Placement, error) {
	f, err := os.Open(path)
	if err != nil {
		return placement.Placement{}, err
	}
	defer f.Close()
	var objects []unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	for {
		var obj map[string]any
		if err := dec.Decode(&obj); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return placement.Placement{}, fmt.Errorf("%s: %w", path, err)
		}
		u := unstructured.Unstructured{Object: obj}
		switch {
		case obj == nil:
		case u.IsList():
			if err := u.EachListItem(func(o kruntime.Object) error {
				objects = append(objects, *o.(*unstructured.Unstructured))
				return nil
			}); err != nil {
				return placement.Placement{}, fmt.Errorf("%s: %w", path, err)
			}
		default:
			objects = append(objects, u)
		}
	}
	return placement.FromObjects(objects, p.Options())
}

// openStore opens a store with an identity's key of a site (config.Key), read at each call, so a rotated key needs no
// restart.
func openStore(keyDir string) func(site string, st placement.Store) (store.Store, error) {
	return func(site string, st placement.Store) (store.Store, error) {
		key, err := config.Key(keyDir, site)
		if err != nil {
			return nil, err
		}
		return st.Open(key)
	}
}

func runReader(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flagset.New("reader", flag.ContinueOnError)
	path := fs.String("config", "/etc/yoink/platform.json", "the cluster's part of the placement")
	keyDir := fs.String("key-dir", "/etc/yoink/reader", "the reader's keys: per site (each site of a plan, an archive bucket's sourceSite) a directory <site> with the files access_key and secret_key")
	every := fs.Duration("every", 5*time.Minute, "how often to poll")
	tolerance := fs.Duration("tolerance", 15*time.Minute, "how far a lock may lie from its write time plus the store's days")
	listen := fs.String("listen", ":9090", "the metrics' address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("reader takes no positional arguments")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	p, err := config.Load(*path)
	if err != nil {
		return err
	}
	_, dyn, err := inCluster()
	if err != nil {
		return err
	}
	reg := &metrics.Registry{}
	r := &reader.Reader{Platform: p, Tolerance: *tolerance, Now: time.Now, Log: log, CopyBudget: time.Duration(p.CopyBudgetSeconds) * time.Second}
	r.Register(reg)
	// the controller reads the findings for the DataSets' locations and lock condition
	if err := metricsServer(ctx, *listen, reg, log, map[string]http.Handler{api.FindingsPath: r.Handler()}); err != nil {
		return err
	}
	for {
		// the placement and the keys are read before every poll, so a changed plan or a rotated key needs no restart
		pl, err := placement.Read(ctx, dyn, p.Options())
		if err == nil {
			for _, e := range pl.Errors() {
				log.Error("a tier's plan cannot be followed", "error", e.Error())
			}
			// a store whose key cannot be read stays in its location, unlisted (reader.Target.Err)
			r.Placement = pl
			r.Locations, err = reader.Locations(p, pl, openStore(*keyDir))
		}
		if err != nil {
			log.Error("the placement or the reader's keys", "error", err.Error())
		}
		if len(r.Locations) == 0 {
			// no placement read yet: the capture site is the one location known to be unread
			r.Unread(p.CaptureSite)
		} else {
			// while the placement cannot be read, the last one's locations are polled
			r.Poll(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*every):
		}
	}
}

// runArchiveDrill tests the newest copy of every archive bucket of the platform file (archivedrill), with the reader's
// key, which reads both regions, and the drill's token for the broker; it fails when any drill fails.
func runArchiveDrill(ctx context.Context, args []string, out io.Writer, version string) error {
	fs := flagset.New("archive-drill", flag.ContinueOnError)
	path := fs.String("config", "/etc/yoink/platform.json", "the cluster's part of the placement and its archive buckets")
	keyDir := fs.String("key-dir", "/etc/yoink/reader", "the reader's keys: per site (each site of a plan, an archive bucket's sourceSite) a directory <site> with the files access_key and secret_key")
	brokerURL := fs.String("broker", "", "the broker's address, which hands the drill the namespace's key and its record's grant")
	tokenFile := fs.String("token-file", "/var/run/secrets/backup-broker/token", "the drill's projected token of the broker's audience")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *brokerURL == "" {
		return errors.New("--broker is required")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	p, err := config.Load(*path)
	if err != nil {
		return err
	}
	if len(p.ArchiveBuckets) == 0 {
		return errors.New("the platform file names no archive bucket")
	}
	pl, err := readPlacement(ctx, p)
	if err != nil {
		return err
	}
	sources, err := p.Sources(pl)
	errs := []error{err}
	httpClient := &http.Client{Timeout: 5 * time.Minute}
	d := &archivedrill.Drill{
		Cluster: p.Cluster, Store: openStore(*keyDir),
		Broker: &broker.DrillClient{URL: *brokerURL, TokenFile: *tokenFile, HTTP: &http.Client{Timeout: 30 * time.Second}},
		HTTP:   httpClient, Version: version, Now: time.Now, Out: out,
	}
	for _, s := range sources {
		if s.Archive == nil {
			continue
		}
		if _, err := d.Run(ctx, s); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.DataSet, err))
		}
	}
	return errors.Join(errs...)
}

// runPointDrill is one phase of an engine's drill of a data set's newest bucket point (pointdrill): point-files writes a
// selection of its files, point-record records the drill with the checks the engine wrote. Both read the first copy of
// the data set's plan that the copier writes, with the reader's key of its site, and reach the broker with the drill's
// token.
func runPointDrill(ctx context.Context, phase string, args []string, out io.Writer, version string) error {
	fs := flagset.New(phase, flag.ContinueOnError)
	path := fs.String("config", "/etc/yoink/platform.json", "the cluster's part of the placement")
	keyDir := fs.String("key-dir", "/etc/yoink/reader", "the reader's keys: per site a directory <site> with the files access_key and secret_key")
	brokerURL := fs.String("broker", "", "the broker's address, which hands the drill the namespace's key and its record's grant")
	tokenFile := fs.String("token-file", "/var/run/secrets/backup-broker/token", "the drill's projected token of the broker's audience")
	dataSet := fs.String("data-set", "", "the data set, <namespace>/<name>")
	tier := fs.String("tier", "", "the data set's tier, whose plan's first copy the copier writes is tested; empty: the cluster's default tier")
	to := fs.String("to", "", "point-files: the directory the files are written into, at their keys")
	state := fs.String("state", "", "the drill's state, which point-files writes and point-record reads")
	result := fs.String("result", "", "point-record: the engine's checks, {\"checks\": [{\"name\", \"result\", \"detail\"}]}")
	var top, smallest list
	fs.Var(&top, "top", "point-files: a prefix whose direct files are written (repeatable)")
	fs.Var(&smallest, "smallest", "point-files: a prefix below which the smallest subdirectory is written (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	namespace, name, ok := strings.Cut(*dataSet, "/")
	if *brokerURL == "" || !ok || *state == "" || (phase == "point-files" && *to == "") || (phase == "point-record" && *result == "") {
		return errors.New("--broker, --data-set <namespace>/<name>, --state and --to (point-files) or --result (point-record) are required")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	p, err := config.Load(*path)
	if err != nil {
		return err
	}
	pl, err := readPlacement(ctx, p)
	if err != nil {
		return err
	}
	if *tier == "" {
		*tier = p.DefaultTier
	}
	plan, _, err := pl.PlanOf(*tier)
	if err != nil {
		return err
	}
	cp, ok := firstCopierCopy(plan)
	if !ok {
		return fmt.Errorf("plan %s has no copy the copier writes", plan.Name)
	}
	points, err := openStore(*keyDir)(cp.Site.Name, cp.Store)
	if err != nil {
		return fmt.Errorf("the reader key: %w", err)
	}
	// the site's objects store is a store of its own, whose endpoint, region and addressing may differ
	objects, err := openStore(*keyDir)(cp.Site.Name, cp.Site.Objects)
	if err != nil {
		return fmt.Errorf("the reader key: %w", err)
	}
	d := &pointdrill.Drill{
		DataSet: repository.DataSet{Cluster: p.Cluster, Namespace: namespace, Name: name}, Points: points, Objects: objects,
		Broker: &broker.DrillClient{URL: *brokerURL, TokenFile: *tokenFile, HTTP: &http.Client{Timeout: 30 * time.Second}},
		HTTP:   &http.Client{Timeout: 5 * time.Minute}, Version: version, Now: time.Now, Out: out,
	}
	if err := d.DataSet.Validate(); err != nil {
		return err
	}
	if phase == "point-files" {
		err := d.Fetch(ctx, pointdrill.Selection{Top: top, Smallest: smallest}, *to, *state)
		if _, serr := os.Stat(*state); err != nil && serr == nil {
			// the state holds the failure, which point-record records: the pod goes on to it
			fmt.Fprintf(out, "the fetch failed, which point-record records: %v\n", err)
			return nil
		}
		return err
	}
	_, err = d.Record(ctx, *state, *result)
	return err
}

// firstCopierCopy is a plan's first copy that the copier writes, after the capture copy.
func firstCopierCopy(plan placement.Plan) (placement.Copy, bool) {
	for _, c := range plan.Copies {
		if !c.Captured() {
			return c, true
		}
	}
	return placement.Copy{}, false
}
