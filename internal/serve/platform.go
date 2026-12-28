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
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/placement"
	"github.com/Yoink-Backup/yoink/internal/reader"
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

func runCopier(ctx context.Context, args []string, out io.Writer, log *slog.Logger) error {
	fs := flagset.New("copier", flag.ContinueOnError)
	path := fs.String("config", "/etc/yoink/platform.json", "the cluster's part of the placement")
	keyDir := fs.String("key-dir", "/etc/yoink/copier", "the copier's keys: per site (each site of a plan) a directory <site> with the files access_key and secret_key")
	budget := fs.Duration("budget", 0, "how long the pass may start work, from its start (0: no limit); each part of it gets an equal share of the time left, and what it leaves is the next pass's. Set it below the Job's deadline by the longest object's copy, so a pass ends by itself")
	copies := fs.Int("copy-workers", copier.DefaultCopyWorkers, "how many stored objects the copier streams into their copies at once; each holds a transfer buffer only")
	tolerance := fs.Duration("tolerance", config.LockTolerance, "how much earlier than its write time plus the class's days a preserved object's lock may end")
	check := fs.String("check-placement", "", "a dry run: read the placement from this file of the cluster's rendered manifests instead of the API server, print the planned work per site and write nothing; it fails when a plan cannot be followed")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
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
		return copier.Check(pl, out)
	}
	pl, err := readPlacement(ctx, p)
	if err != nil {
		return err
	}
	kube, dyn, err := inCluster()
	if err != nil {
		return err
	}
	// API and Events serve the preservations, which only a placement with a preservation class has
	c := &copier.Copier{Platform: p, Placement: pl, Store: openStore(*keyDir), Log: log, CopyWorkers: *copies,
		API: dyn, Tolerance: *tolerance, Events: kube.CoreV1()}
	if *budget > 0 {
		c.Deadline = time.Now().Add(*budget)
	}
	res, err := c.Once(ctx)
	log.Info("copied", "copied", res.Copied, "present", res.Present, "waiting", res.Waiting, "failed", res.Failed, "deferred", res.Deferred, "unplanned", res.Unplanned, "expired", res.Expired)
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
	keyDir := fs.String("key-dir", "/etc/yoink/reader", "the reader's keys: per site (each site of a plan) a directory <site> with the files access_key and secret_key")
	every := fs.Duration("every", 5*time.Minute, "how often to poll")
	tolerance := fs.Duration("tolerance", config.LockTolerance, "how far a lock may lie from its write time plus the store's days")
	listen := fs.String("listen", ":9090", "the metrics' address")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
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
	r := &reader.Reader{Platform: p, Tolerance: *tolerance, Now: time.Now, Log: log, CopyBudget: time.Duration(p.CopyBudgetSeconds) * time.Second,
		Open: openStore(*keyDir), PreservationAPI: dyn,
		// half the interval, so a slow preservation bucket starts the next poll of the repositories at most that late
		PreservationBudget: *every / 2}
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
			r.Locations, err = reader.Locations(pl, openStore(*keyDir))
		}
		if err != nil {
			log.Error("the placement or the reader's keys", "error", err.Error())
		}
		// the observed data sets and every data set's newest restores are read before every poll too; while the
		// DataSets cannot be listed, the last ones are polled and served
		observed, err := reader.Sources(ctx, dyn)
		if err != nil {
			log.Error("the observed data sets", "error", err.Error())
		}
		if observed.Sources != nil || observed.Listed != nil || observed.Restored != nil || observed.RestoreTests != nil || err == nil {
			r.Sources, r.Listed, r.Restored, r.RestoreTests = observed.Sources, observed.Listed, observed.Restored, observed.RestoreTests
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
