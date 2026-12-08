// Package serve holds the commands the backup platform runs inside a cluster: the broker, the coordinator and
// its steps (the seal, fetch and materialize workers among them), the archive API server (api), and install, which copies the program into a tool
// image. They read their
// configuration from options and mounted files, never from a person's kubeconfig.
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
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/archive/archiveserver"
	"github.com/Yoink-Backup/yoink/internal/backend"
	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/config"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/copier"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/s3"
	"github.com/Yoink-Backup/yoink/internal/store"
	"github.com/Yoink-Backup/yoink/internal/validate"
	"github.com/Yoink-Backup/yoink/internal/web"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// Commands are the in-cluster commands' names.
var Commands = []string{"broker", "worker", "install", "seed-path", "copier", "reader", "web", "restore-admission", "enrollment", "coordinator", "procedure-step", "procedure-done", "procedure-claim", "list-step", "list-report", "external-step", "external-report", "external-hold", "external-access-report", "procedure-dispatch", "freeze-capture", "prepare-step", "materialize-runtime", "bundle", "isolation-check", "api"}

// Subcommands are the commands whose first argument names what they do, each with its own flags.
var Subcommands = map[string][]string{
	"worker": {"seal", "fetch", "materialize"},
}

// Flagless are the commands that take no flags, only arguments or none; `yoink check-deployment` never runs them.
var Flagless = []string{"install", "seed-path", "procedure-done", "list-step", "list-report", "external-step", "external-report", "external-hold", "external-access-report"}

// DeploymentFiles are, per in-cluster command, the flags that name a file the deployment gives it, each with the check
// the command runs on that file when it starts. `yoink check-deployment` runs it on the file the deployment renders,
// with the path of the whole render, for a check that also reads what else the deployment declares.
var DeploymentFiles = map[string]map[string]func(path, render string) error{
	"copier": {"config": followsPlacement},
	"reader": {"config": followsPlacement},
	"coordinator": {"bundle-config": func(path, _ string) error {
		_, err := coordinator.LoadBundleConfig(path)
		return err
	}},
	"web": {
		"fleet":         func(path, _ string) error { _, err := web.LoadFleet(path, web.Jobs{}); return err },
		"right-holders": func(path, _ string) error { _, err := web.ReadRightHolders(path); return err },
	},
}

// followsPlacement loads the cluster's part of the placement and resolves the whole placement from the render, as the
// copier's dry run does (copier --check-placement): every plan the render declares must be one it can follow.
func followsPlacement(path, render string) error {
	p, err := config.Load(path)
	if err != nil {
		return err
	}
	pl, err := renderedPlacement(render, p)
	if err != nil {
		return err
	}
	return copier.Check(pl, io.Discard)
}

// Usage lists them.
const Usage = `  broker     [options]                      the broker: grants for the coordinator's seal and fetch Jobs
  worker     seal|fetch|materialize [options]  a seal, fetch or materialize Job of the coordinator in the data's namespace
  freeze-capture [options]                  save the registered source and capture and recovery declarations
  prepare-step [options]                    prepare a native step from a pinned catalog and request
  coordinator --cluster <name> --journal <ns> --image <ref> --isolation-probe <name>=<host>:<port>   schedule and run registered capture procedures
  procedure-dispatch [options]              issue one ticket and release its approved suspended native Job
  procedure-claim [options]                 claim one authorized Kubernetes step from its trusted init container
  materialize-runtime [options]             stage the approved runtime from its ordered registry and retained sources
  bundle --cluster <name> --bucket <region>/<bucket> ... --stage-in <dir>   publish the cluster's recovery bundle: every
             runtime image its procedures declare and this program, for a restore without registry, forge or cluster
  procedure-step --digest <sha256>          run a frozen native step inside its isolated tool container
  procedure-done                            end a step Pod whose init containers ran its steps
  isolation-check --endpoint <name>=<host:port> [options]   prove from inside a restore test's target that it reaches nothing
  install    <path>                         copy this program to <path>, for an engine's image
  seed-path  <from> <to>                    copy a directory of a step's image into its writable directory of that path
  restore-admission [options]               validate isolated procedure restore requests as the API caller
  enrollment --cluster <name>               register subjects selected by backup enrollment policies
  copier     --config <file>                write every copy of each point that its tier's plan names
  reader     --config <file>                serve each data set's newest backup per site and each object's lock check
  web        --cluster <name> --region <r> --remote-region <r>   show this cluster's backup status
  api        --bucket <log bucket> --cluster <name> --points <region>=<bucket> [options]   serve the kept step logs and the
             recovery points as the aggregated API archive.yoink-backup.org`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// Main runs one in-cluster command and returns its exit code.
func Main(ctx context.Context, args []string, stderr io.Writer, version string) int {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	err := run(ctx, args, stderr, log, version)
	if errors.Is(err, flag.ErrHelp) {
		return 2
	}
	if err != nil {
		log.Error(args[0]+" failed", "error", err.Error())
		return 1
	}
	return 0
}

// Validated are the in-cluster commands a deployment renders, each of which validates its command line (Validate).
var Validated = []string{"api", "broker", "coordinator", "copier", "reader", "restore-admission", "enrollment", "web"}

// Validate runs a command line as far as its command checks its arguments before it starts (internal/validate): it
// returns what the command refuses, and nil for a line it takes. A command that is not Validated, or that ends without
// reaching its validation, is refused.
func Validate(ctx context.Context, line []string) error {
	if len(line) == 0 || !slices.Contains(Validated, line[0]) {
		return fmt.Errorf("%v: the command does not validate its command line", line)
	}
	err := run(validate.Only(ctx), line, io.Discard, slog.New(slog.NewTextHandler(io.Discard, nil)), "")
	switch {
	case errors.Is(err, validate.ErrValidated):
		return nil
	case err == nil:
		return fmt.Errorf("%s ended without validating its command line", line[0])
	}
	return err
}

func run(ctx context.Context, args []string, stderr io.Writer, log *slog.Logger, version string) error {
	var err error
	switch args[0] {
	case "broker":
		err = runBroker(ctx, args[1:], log)
	case "worker":
		err = runWorker(ctx, args[1:], log, version)
	case "install":
		err = install(args[1:])
	case "seed-path":
		err = seedPath(args[1:])
	case "freeze-capture":
		err = runFreezeCapture(ctx, args[1:], os.Stdout)
	case "prepare-step":
		err = runPrepareStep(args[1:], os.Stdout)
	case "coordinator":
		err = runCoordinator(ctx, args[1:], log)
	case "procedure-dispatch":
		err = runProcedureDispatch(ctx, args[1:])
	case "procedure-claim":
		err = runProcedureClaim(ctx, args[1:])
	case "materialize-runtime":
		err = materializeRuntime(ctx, args[1:], os.Stdout, stderr)
	case "bundle":
		err = runBundle(ctx, args[1:], os.Stdout, stderr, bundleDeps{runtimes: clusterRuntimes, pull: pullRegistry, executable: os.Executable,
			open: backend.Open, getenv: os.Getenv, now: time.Now})
	case "procedure-step":
		err = runProcedureStep(ctx, args[1:])
	case "procedure-done":
		err = procedureDone(args[1:])
	case "list-step":
		err = listStep(ctx, args[1:], stderr)
	case "list-report":
		err = listReport(args[1:], os.Stdout)
	case "external-step":
		err = externalStep(ctx, args[1:], os.Stdout, stderr)
	case "external-report":
		err = externalReport(args[1:], os.Stdout)
	case "external-hold":
		err = externalHold(ctx, args[1:], os.Stdout)
	case "external-access-report":
		err = externalAccessReport(args[1:], os.Stdout)
	case "isolation-check":
		err = runIsolationCheck(ctx, args[1:], os.Stdout, os.Getenv, nil)
	case "restore-admission":
		err = runRestoreAdmission(ctx, args[1:])
	case "enrollment":
		err = runEnrollment(ctx, args[1:], log)
	case "copier":
		err = runCopier(ctx, args[1:], os.Stdout, log)
	case "reader":
		err = runReader(ctx, args[1:], log)
	case "web":
		err = runWeb(ctx, args[1:])
	case "api":
		err = archiveserver.Run(ctx, args[1:], StopDelay)
	}
	return err
}

// The client's request rate towards the API server. client-go's defaults (5 a second, bursts of 10) held the broker
// back to about one grant a second, each of which reviews a token and reads the seal's run.
const (
	clientQPS   = 50
	clientBurst = 100
)

// limitRequests names the program and sets its request rate towards the API server.
func limitRequests(config *rest.Config) {
	config.UserAgent = "yoink"
	config.QPS, config.Burst = clientQPS, clientBurst
}

func inCluster() (kubernetes.Interface, dynamic.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, err
	}
	limitRequests(config)
	core, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := dynamic.NewForConfig(config)
	return core, dyn, err
}

// brokerFlags reads the broker's flags: its configuration, how it opens its repositories, its tokens' audience and its
// address.
// brokerServing is how the broker serves: its workers' token audience, its address and its stop delay.
type brokerServing struct {
	audience, listen string
	stopDelay        time.Duration
	// importNamespace is the namespace of the ClusterBackupImports' Secrets; empty serves no import
	importNamespace string
}

func brokerFlags(args []string) (c broker.Config, open func(string, store.Credentials) (store.Store, error), serving brokerServing, err error) {
	fs := flagset.New("broker", flag.ContinueOnError)
	var escrow list
	fs.StringVar(&c.Cluster, "cluster", "", "the cluster's name, the repository's first path element")
	fs.StringVar(&c.Region, "region", "", "the in-region repositories' region, which the s3 driver signs its requests for")
	fs.StringVar(&c.Site, "site", "", "the capture site, whose directory of --key-dir holds the writer's key (default: --region, for a site named like its region)")
	fs.StringVar(&c.BackupBucket, "backup-bucket", "", "the backups' repository")
	fs.StringVar(&c.RecordBucket, "record-bucket", "", "the records' repository")
	fs.StringVar(&c.ObjectBucket, "object-bucket", "", "the objects repository: the stored objects that runs reference")
	fs.Var(&escrow, "escrow", "the trust zone's escrow recipient, age1… (repeatable)")
	fs.StringVar(&c.KeyDir, "key-dir", "/etc/yoink/writer", "the writer's keys: the directory <site> of its --site with the files access_key and secret_key")
	fs.StringVar(&c.MasterFile, "master-file", "/etc/yoink/master/master", "the cluster's restore master: its bytes, at least 32")
	fs.DurationVar(&c.UploadFor, "upload-grant", 15*time.Minute, "how long an upload grant lasts")
	fs.DurationVar(&c.ReadFor, "read-grant", time.Hour, "how long a read grant lasts")
	listenFlag := fs.String("listen", ":8080", "the API's address")
	stopDelay := fs.Duration("stop-delay", StopDelay, "how long the server keeps taking requests, its readiness failing, after it is told to stop and before it drains")
	fs.StringVar(&c.Coordinator, "coordinator", "", "the coordinator's ServiceAccount, <namespace>/<name>: the one reader of points' catalogs")
	fs.StringVar(&c.Archive, "archive", "", "the archive API's ServiceAccount, <namespace>/<name>: the one that asks for downloads of points' files; empty serves none")
	audienceFlag := fs.String("audience", "backup-broker", "the audience of the workers' tokens")
	importNamespace := fs.String("import-namespace", "", "the namespace of the ClusterBackupImports' Secrets, the platform's own; empty serves no import")
	driver := fs.String("driver", s3.Driver, "the in-region repositories' backend: "+strings.Join(backend.Drivers, ", "))
	endpoint := fs.String("endpoint", "", "the in-region repositories' object storage, its base URL (the s3 endpoint, the Azure storage account's blob endpoint, Google Cloud Storage's XML API); for s3 also --region-endpoint <region>=<base URL>")
	pathStyle := fs.Bool("path-style", false, "s3: address buckets by path (<base URL>/<bucket>) instead of by host name (<bucket>.<host>)")
	accountKey := fs.Bool("account-key", false, "azureBlob: the writer's key is the storage account's key, which controls the whole account, instead of a client identity")
	addresses := s3.AddressFlags(fs)
	if err := fs.Parse(args); err != nil {
		return c, nil, serving, err
	}
	if c.Site == "" {
		c.Site = c.Region
	}
	if c.Cluster == "" || c.Region == "" || c.BackupBucket == "" || c.RecordBucket == "" || c.ObjectBucket == "" || len(escrow) == 0 {
		return c, nil, serving, errors.New("--cluster, --region, --backup-bucket, --record-bucket, --object-bucket and --escrow are required")
	}
	spec := backend.Spec{Driver: *driver, Endpoint: *endpoint, Region: c.Region, PathStyle: *pathStyle, AccountKey: *accountKey}
	if spec.Driver == s3.Driver && spec.Endpoint == "" {
		// the s3 endpoint of the region as --region-endpoint names it, with --s3-path-style
		stores, err := addresses()
		if err != nil {
			return c, nil, serving, err
		}
		if err := stores.Require(c.Region); err != nil {
			return c, nil, serving, err
		}
		spec.Endpoint, spec.PathStyle = stores[c.Region].Base(), spec.PathStyle || stores[c.Region].PathStyle()
	}
	for _, bucket := range []string{c.BackupBucket, c.RecordBucket, c.ObjectBucket} {
		spec.Bucket = bucket
		if err := backend.Check(spec); err != nil {
			return c, nil, serving, fmt.Errorf("the repository %s: %w", bucket, err)
		}
	}
	open = func(bucket string, key store.Credentials) (store.Store, error) {
		s := spec
		s.Bucket = bucket
		return backend.Open(s, key)
	}
	if _, err := repository.ParseRecipients(escrow); err != nil {
		return c, nil, serving, err
	}
	c.Escrow, c.PartSize = escrow, repository.PartSize
	return c, open, brokerServing{audience: *audienceFlag, listen: *listenFlag, stopDelay: *stopDelay, importNamespace: *importNamespace}, nil
}

func runBroker(ctx context.Context, args []string, log *slog.Logger) error {
	c, open, serving, err := brokerFlags(args)
	if err != nil {
		return err
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	core, dyn, err := inCluster()
	if err != nil {
		return err
	}
	s := &broker.Server{
		Config: c, Reviewer: broker.KubeReviewer{Core: core, Audience: serving.audience},
		// the captured procedure runs the coordinator's seal Jobs write
		Sealable: broker.KubeSealable{Dyn: dyn},
		// the procedure points an open Restore asks for, which the coordinator's fetch Jobs read
		Fetchable: broker.KubeFetchable{Dyn: dyn},
		// the ClusterBackupImports through which a Restore reads another cluster's point, and their repositories
		Imports:    broker.KubeImports{Dyn: dyn, Core: core, Namespace: serving.importNamespace},
		OpenImport: openImport,
		Now:        time.Now, Open: open, Log: log,
	}
	if c.Archive != "" {
		// a download's person is asked about with a SubjectAccessReview and recorded as an Event on the DataSet
		instance, _ := os.Hostname()
		downloads := broker.KubeDownloads{Core: core, Dyn: dyn, Instance: instance}
		s.Downloads, s.Audit = downloads, downloads
	}
	reg := &metrics.Registry{}
	s.Register(reg)
	ln, err := net.Listen("tcp", serving.listen)
	if err != nil {
		return err
	}
	log.Info("broker listening", "address", serving.listen, "cluster", c.Cluster, "repository", c.BackupBucket)
	return Serve(ctx, &http.Server{Handler: s.Handler(reg), ReadHeaderTimeout: 10 * time.Second}, ln, serving.stopDelay, 10*time.Second)
}

// StopDelay is how long a platform server keeps taking new connections after it is told to stop, while its Service
// still sends it some: longer than the endpoints take to drop a terminating Pod, well within the Pod's grace period.
const StopDelay = 10 * time.Second

// Serve serves until ctx ends, then keeps taking requests for delay while it answers GET /healthz and /readyz 503, so
// its readiness fails and the endpoints drop it before it stops listening, and then stops taking requests and lets the
// ones in flight finish for up to drain before it returns: a rollout refuses no connection and cuts off no request.
func Serve(ctx context.Context, server *http.Server, ln net.Listener, delay, drain time.Duration) error {
	var stopping atomic.Bool
	if next := server.Handler; next != nil {
		server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if stopping.Load() && r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") {
				http.Error(w, "stopping", http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		stopping.Store(true)
		time.Sleep(delay)
		shutdown, cancel := context.WithTimeout(context.Background(), drain)
		defer cancel()
		done <- server.Shutdown(shutdown)
	}()
	if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return <-done
}

func runWorker(ctx context.Context, args []string, log *slog.Logger, version string) error {
	if len(args) == 0 || !slices.Contains(Subcommands["worker"], args[0]) {
		return errors.New("worker " + strings.Join(Subcommands["worker"], "|"))
	}
	fs := flagset.New("worker", flag.ContinueOnError)
	brokerURL := fs.String("broker", "http://backup-broker.backup.svc:8080", "the broker's address")
	tokenFile := fs.String("token-file", "/var/run/secrets/backup-broker/token", "the projected ServiceAccount token")
	dataSet := fs.String("data-set", "", "the data set: its DataSet's name in this namespace")
	tier := fs.String("tier", "", "a seal's tier")
	interval := fs.Duration("interval", 0, "a seal's interval")
	backup := fs.String("backup", "", "a seal's Backup, whose capture finished")
	point := fs.String("point", "/point", "a seal's captured point directory")
	sealDir := fs.String("seal", api.SealDir, "a seal's directory with catalog.json and evidence.json from the coordinator")
	recoveryPoint := fs.String("recovery-point", "", "a fetch's point, by its manifest's sha256:<hex>")
	fetchOut := fs.String("fetch-out", api.FetchDir, "a fetch's directory for the point's catalog.json, evidence.json and object indexes")
	artifact := fs.String("artifact", "", "a materialize step's object set")
	materializeDir := fs.String("materialize-dir", "", "a materialize step's directory of the run volume")
	target := fs.String("target", "", "a materialize step's target bucket credential directory (endpoint, region, bucket, access-key-id, secret-access-key)")
	inventory := fs.String("inventory", "", "a materialize step's capture inventory of its set in the fetched point, which the set's index must cover")
	written := fs.String("written-inventory", "", "a new file a materialize step writes the inventory of what it wrote into")
	sample := fs.Bool("sample", false, "a restore test's materialize step: write only a sample of the set into the target, check every object")
	sampleObjects := fs.Int("sample-objects", worker.DefaultSample.MaxObjects, "the objects a sample adds beyond one of each form")
	sampleBytes := fs.Int64("sample-bytes", worker.DefaultSample.MaxBytes, "the bytes of the objects a sample adds beyond one of each form")
	existingEmpty := fs.Bool("existing-empty", false, "a materialize step's target is an existing store's bucket, which must be empty (an into's)")
	keysFrom := fs.String("keys-from", "", `a file an earlier step wrote, {"keys": [...]}: a materialize step writes exactly these keys and checks every object`)
	verifySlices := fs.Int("verify-slices", 0, "a rotating restore test's number of slots: it reads back the older stored copies of its slot only")
	verifySlot := fs.Int("verify-slot", 0, "a rotating restore test's slot")
	verifyNewAfter := fs.String("verify-new-after", "", "a rotating restore test reads back every copy stored after this time (RFC 3339)")
	objectWorkers := fs.Int("object-workers", worker.DefaultObjectWorkers, "how many objects a seal or a materialize moves at once")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *dataSet == "" {
		return errors.New("--data-set is required")
	}
	job := &worker.Job{
		Broker: &broker.Client{URL: *brokerURL, TokenFile: *tokenFile, HTTP: &http.Client{Timeout: 2 * time.Minute}},
		HTTP:   &http.Client{Timeout: 30 * time.Minute}, DataSet: *dataSet, Tier: *tier,
		Interval: *interval, Version: version, Now: time.Now, Log: log, ObjectWorkers: *objectWorkers,
	}
	switch args[0] {
	case "seal":
		return sealPoint(ctx, job, *backup, *point, *sealDir)
	case "fetch":
		return fetchPoint(ctx, job, *recoveryPoint, *point, *fetchOut)
	}
	in := worker.MaterializeInput{Point: *recoveryPoint, Artifact: *artifact, Indexes: *fetchOut, Dir: *materializeDir, Inventory: *inventory, Written: *written, ExistingEmpty: *existingEmpty, KeysFrom: *keysFrom}
	if *sample {
		in.Sample = &worker.Sample{MaxObjects: *sampleObjects, MaxBytes: *sampleBytes}
	}
	if *verifySlices > 1 {
		after, err := time.Parse(time.RFC3339, *verifyNewAfter)
		if err != nil || *verifySlot < 0 || *verifySlot >= *verifySlices {
			return errors.New("--verify-slices needs --verify-slot below it and --verify-new-after as RFC 3339")
		}
		in.Verify = &worker.Rotation{Slices: *verifySlices, Slot: *verifySlot, NewAfter: after}
	}
	return materializePoint(ctx, job, in, *target)
}

// install copies the running program to a path, so that a step's runtime image, the one its target's project publishes,
// runs it from a shared volume.
func install(args []string) error {
	if len(args) != 1 {
		return errors.New("install <path>")
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "installed", args[0])
	return nil
}

// openImport opens a bucket of a ClusterBackupImport's repository, <region>/<bucket>, at its S3 endpoint with the
// import's credential, signed for the region.
func openImport(repo api.ImportRepository, bucket string, key store.Credentials) (store.Store, error) {
	region, name, ok := strings.Cut(bucket, "/")
	if !ok || region == "" || name == "" {
		return nil, fmt.Errorf("the import's repository %q is not <region>/<bucket>", bucket)
	}
	spec := backend.Spec{Driver: s3.Driver, Endpoint: strings.TrimSuffix(repo.Endpoint, "/"), Region: region, Bucket: name, PathStyle: repo.PathStyle}
	if err := backend.Check(spec); err != nil {
		return nil, fmt.Errorf("the import's repository %s: %w", bucket, err)
	}
	return backend.Open(spec, key)
}
