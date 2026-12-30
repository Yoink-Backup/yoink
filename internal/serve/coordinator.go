package serve

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/deploy"
	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/contentdigest"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/isolation"
	"github.com/Yoink-Backup/yoink/internal/metrics"
	"github.com/Yoink-Backup/yoink/internal/validate"

	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// runCoordinator schedules capture runs of registered DataSets and advances every unfinished Backup. Replicas elect
// one leader through a Lease in the journal namespace; only the leader acts.
func runCoordinator(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flagset.New("coordinator", flag.ContinueOnError)
	periodicRuns := fs.Bool("periodic-runs", true, "schedule tier-based captures and restore tests")
	cluster := fs.String("cluster", "", "the cluster identity supplied by the administrator")
	journal := fs.String("journal", "", "the platform's namespace for catalogs, approvals and step tickets")
	brokerURL := fs.String("broker", "http://backup-broker.backup.svc:8080", "the broker's address, for seal Jobs")
	readerURL := fs.String("reader", "", "the age reader's address (http://<host>:<port>), for the data sets' sizes and the storage quotas; without it no size is recorded and no quota evaluated")
	image := fs.String("image", "", "this program's image, repository@sha256, for the steps' claim and install containers")
	priorityClass := fs.String("workload-priority-class-name", "", "Kubernetes PriorityClass for newly created workload Jobs and target Pods")
	storageClass := fs.String("storage-class", "", "StorageClass of the runs' encrypted volumes (empty: the cluster default)")
	volume := fs.String("run-volume", "10Gi", "size of a run's volume")
	deadline := fs.Duration("step-deadline", 3*time.Hour, "deadline of one native step")
	transferMemory := fs.String("transfer-memory", "", "memory limit of the seal, stream and fetch workers' containers, a quantity such as 2Gi, at least their request; "+
		"each holds its point's chunk index, and its Go soft limit is nine tenths of this. Empty: "+coordinator.TransferResources.Limits.Memory().String())
	transferCPU := fs.String("transfer-cpu", "", "CPU limit of the seal, stream and fetch workers' containers, a quantity such as 2 or 1500m, at least their request, "+
		"for a namespace whose ResourceQuota bounds limits.cpu; a restore stream's server spends about 10 ms of CPU on each MB it serves, so the limit bounds the stream's rate. "+
		"Empty: no CPU limit")
	transferCPURequest := fs.String("transfer-cpu-request", "", "CPU request of the seal, stream and fetch workers' containers, a positive quantity such as 1 or 500m: "+
		"the scheduler places a worker where this much CPU is free, and a large restore's stream server uses about a core. Empty: "+coordinator.TransferResources.Requests.Cpu().String())
	placement := fs.Duration("placement-deadline", coordinator.DefaultPlacementDeadline, "how long a run's stream server and the step Pods beside it may stay unschedulable before the server moves or the run fails")
	copyWait := fs.Duration("copy-wait", coordinator.DefaultCopyWait, "how long after its request a restore test waits for the point's copy at the site its rule names, before it fails")
	listNamespace := fs.String("external-points-namespace", "", "the platform's namespace for external points, where the ExternalPointPolicies' list Jobs run with their credentials; without it no policy's points are listed")
	listDeadline := fs.Duration("list-deadline", 10*time.Minute, "deadline of one list step")
	changeImage := fs.String("change-test-platform-image", "", "the platform image, repository@sha256, whose program the change tests' steps run "+
		"with (a DataSet labelled "+api.LabelChangeTest+"); empty, --image. Its digest is part of each procedure's content digest")
	candidateFile := fs.String("change-test-platform-digest-file", "", "file containing a candidate sha256 digest for change tests in --change-test-candidate-namespace")
	candidateNS := fs.String("change-test-candidate-namespace", "", "namespace whose change tests use --change-test-platform-digest-file")
	every := fs.Duration("every", 15*time.Second, "how often to look at the runs")
	listen := fs.String("listen", ":9090", "the metrics' address")
	bundleConfig := fs.String("bundle-config", "", "the recovery bundle's configuration (coordinator.BundleConfig, JSON): the coordinator keeps the bundle when given")
	var probeFlags list
	fs.Var(&probeFlags, "isolation-probe", "<name>=<host>:<port>: an endpoint a restore test's target must not reach besides the "+
		"cluster's DNS and API server, such as the infrastructure's API or object storage, reported as the check <name> (repeatable; at least one)")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	size, err := resource.ParseQuantity(*volume)
	if *cluster == "" || *journal == "" || *image == "" || err != nil || *every <= 0 || *deadline <= 0 || *placement <= 0 || *copyWait < 0 || fs.NArg() != 0 {
		return errors.New("coordinator requires --cluster, --journal, --image, a valid --run-volume and positive durations")
	}
	transfer, err := TransferResources(*transferMemory, *transferCPU, *transferCPURequest)
	if err != nil {
		return err
	}
	if *changeImage == "" {
		*changeImage = *image
	}
	if _, err := contentdigest.PlatformImageDigest(*changeImage); err != nil {
		return fmt.Errorf("--change-test-platform-image: %w", err)
	}
	if *candidateFile != "" || *candidateNS != "" {
		if *candidateFile == "" || len(kvalidation.IsDNS1123Label(*candidateNS)) != 0 || !strings.Contains(*changeImage, "@") {
			return errors.New("--change-test-platform-digest-file requires --change-test-candidate-namespace and a repository image pinned by digest")
		}
	}
	probes, err := isolationProbes(probeFlags)
	if err != nil {
		return err
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	// the file the deployment mounts, which check-deployment checks on its own (DeploymentFiles)
	var bundle *coordinator.BundleConfig
	if *bundleConfig != "" {
		if bundle, err = coordinator.LoadBundleConfig(*bundleConfig); err != nil {
			return err
		}
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.UserAgent = "yoink-coordinator"
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	platform, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	registrations, err := enrollmentController(cfg, *cluster)
	if err != nil {
		return err
	}
	// each run's steps and outcome as Events on the run and its DataSet
	recorder, stop := eventRecorder(kube, "yoink-coordinator")
	defer stop()
	// the CRDs first: without one the coordinator needs it cannot work; another build's schema is only reported
	reg := &metrics.Registry{}
	differs := reg.New("yoink_crd_schema_differs", "gauge", "1 for a CRD version the cluster serves whose schema differs from the coordinator's build.")
	if err := checkCRDs(ctx, platform, deploy.CRDs, recorder, differs, log); err != nil {
		return err
	}
	audiences, err := tokenAudiences(serviceAccountTokenFile)
	if err != nil {
		return fmt.Errorf("the API server's audiences, from the coordinator's own token: %w", err)
	}
	runner := &coordinator.Runner{
		Cluster: *cluster, Kube: kube, Platform: platform, Registrations: registrations, Journal: *journal,
		PlatformImage: *image, Broker: *brokerURL, StorageClass: *storageClass, RunVolume: size, StepDeadline: *deadline, PlacementDeadline: *placement, CopyWait: *copyWait, Now: time.Now, Log: log,
		StepResources: coordinator.DefaultStepResources, TransferResources: transfer, Events: recorder, Isolation: targetIsolation(cfg.Host, probes),
		APIAudiences: audiences, WorkloadPriorityClassName: *priorityClass,
	}
	catalogs := coordinator.BrokerCatalogs{URL: *brokerURL, TokenFile: "/var/run/secrets/backup-broker/token", HTTP: &http.Client{Timeout: time.Minute}}
	runner.Catalogs, runner.Chains = catalogs, catalogs
	identity, err := os.Hostname()
	if err != nil {
		return err
	}
	// only the leader passes, so only the leader serves a pass time: a rollout's health check reads that one coordinator
	// reaches every run, as it read the controller's reconcile time before
	passed := reg.New("yoink_coordinator_pass_timestamp_seconds", "gauge", "When the coordinator last completed a pass over every run.")
	refused := reg.New("yoink_restore_test_refused", "gauge", "1 for a DataSet whose scheduled restore test the cluster refused to create in the last pass.")
	unknownTier := reg.New("yoink_external_tier_unknown", "gauge", "1 for an External DataSet whose store names a tier that does not exist.")
	subjectNotReady := reg.New("yoink_backup_subject_not_ready", "gauge",
		"1 for a DataSet whose subject has never been Ready and whose first slot waits for it (state Waiting) or whose newest finished scheduled Backup ended SubjectNotReady (state Ended).")
	scheduler := &coordinator.Scheduler{Platform: platform, Now: time.Now, Log: log, Events: recorder, Refused: refused, UnknownTier: unknownTier,
		Subjects: registrations.StoreResource, SubjectNotReady: subjectNotReady, DisablePeriodicRuns: !*periodicRuns,
		Points: catalogs, Kube: kube, Journal: *journal}
	// the data sets' sizes and the storage quotas, from the age reader's measurements: evaluated before the runs are
	// scheduled, so a quota that refuses is known when the first slot of a new leader comes
	first := extraPass{"storage quotas", func(context.Context) error { return nil }}
	var captureRefused func(namespace, name string) string
	if *readerURL != "" {
		storage := &coordinator.Storage{Platform: platform, Now: time.Now, Events: recorder, Log: log,
			Findings: coordinator.ReaderFindings(*readerURL, &http.Client{Timeout: time.Minute})}
		storage.Register(reg)
		runner.CaptureRefused, scheduler.CaptureRefused, first.pass = storage.CaptureRefused, storage.CaptureRefused, storage.Pass
		captureRefused = storage.CaptureRefused
	} else {
		log.Warn("no age reader's address (--reader): the data sets' sizes are not recorded and no storage quota is evaluated")
	}
	// the moves beside the runs': the replacement checks, the enrollment's coverage, and the recovery bundle where the
	// deployment keeps one
	replacements := &coordinator.Replacements{Runner: runner, Points: catalogs, Failed: coordinator.NewReplacementMetrics(reg)}
	// the enrollment's coverage: every subject a policy selects, with its registration state, read without writing
	coverage := &coordinator.Coverage{Now: time.Now, Preview: func(ctx context.Context) ([]enrollment.Result, error) {
		report, err := registrations.Preview(ctx, nil)
		return report.Results, err
	}}
	coverage.Register(reg)
	username, err := tokenSubject(serviceAccountTokenFile)
	if err != nil {
		return fmt.Errorf("the coordinator's username, from its own token: %w", err)
	}
	// the change tests: a restore test of each labelled DataSet whose procedure's content digest changed
	changes := &coordinator.ChangeTester{Platform: platform, Image: *changeImage, CandidateDigestFile: *candidateFile, CandidateNamespace: *candidateNS, Identity: username, Now: time.Now, Log: log,
		CaptureRefused: captureRefused, Subjects: registrations.StoreResource}
	changes.Register(reg)
	extras := []extraPass{{"replacement checks", replacements.Pass}, {"enrollment coverage", coverage.Pass}, {"change tests", changes.Pass}}
	holds := func(context.Context) error { return nil }
	if *listNamespace != "" {
		// the points someone else makes: each ExternalPointPolicy's list action, once per poll
		lister := &coordinator.Lister{Kube: kube, Platform: platform, Namespace: *listNamespace, Journal: *journal, PlatformImage: *image,
			WorkloadPriorityClassName: *priorityClass, Deadline: *listDeadline, Resources: coordinator.DefaultStepResources, Now: time.Now, Log: log}
		lister.Register(reg)
		// and their restores: the procedure's restore, verify and release actions, in the same namespace
		runner.External = lister
		extras = append(extras, extraPass{"external points", lister.Pass})
		holds = lister.ReadHolds
	} else {
		log.Warn("no namespace for external points (--external-points-namespace): no ExternalPointPolicy's points are listed")
	}
	if bundle != nil {
		bundler := &coordinator.Bundler{Runner: runner, Config: *bundle, Metrics: coordinator.NewBundleMetrics(reg)}
		extras = append(extras, extraPass{"recovery bundle", bundler.Pass})
	}
	if err := metricsServer(ctx, *listen, reg, log, nil); err != nil {
		return err
	}
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: *journal, Name: "yoink-coordinator"},
		Client:     kube.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: identity},
	}
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock: lock, ReleaseOnCancel: true, LeaseDuration: 30 * time.Second, RenewDeadline: 20 * time.Second, RetryPeriod: 5 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				wake := make(chan struct{}, 1)
				if err := watchRuns(ctx, kube, platform, wake); err != nil {
					// the interval's passes carry on alone
					log.Error("the watch of the runs did not start", "error", err)
				}
				lead(ctx, holds, holdEvery, log, func(ctx context.Context) {
					coordinate(ctx, scheduler, runner, first, extras, *every, passed, log, wake)
				})
			},
			OnStoppedLeading: func() { log.Info("coordinator stopped leading") },
		},
	})
	return ctx.Err()
}

// isolationProbes reads the coordinator's --isolation-probe flags, <name>=<host>:<port> each, in their order. It refuses
// none at all, since a target's check would then prove nothing about the outside, a name the check would refuse, a
// malformed address and a probe given twice.
func isolationProbes(values []string) ([]coordinator.Endpoint, error) {
	if len(values) == 0 {
		return nil, errors.New("coordinator requires at least one --isolation-probe <name>=<host>:<port>: what a restore test's " +
			"target must not reach besides the cluster's DNS and API server, such as the infrastructure's API and object storage")
	}
	var probes []coordinator.Endpoint
	for _, v := range values {
		name, address, _ := strings.Cut(v, "=")
		if err := isolation.EndpointName(name); err != nil {
			return nil, fmt.Errorf("--isolation-probe %q: %w", v, err)
		}
		host, port, err := net.SplitHostPort(address)
		n, portErr := strconv.Atoi(port)
		if err != nil || host == "" || portErr != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("--isolation-probe %q is no <name>=<host>:<port>", v)
		}
		p := coordinator.Endpoint{Name: name, Host: host, Port: n}
		if slices.Contains(probes, p) {
			return nil, fmt.Errorf("--isolation-probe %q is given twice", v)
		}
		probes = append(probes, p)
	}
	return probes, nil
}

// targetIsolation is what every restore test's target must not reach: the cluster's DNS servers (the coordinator's own
// nameservers, which the kubelet gives every Pod of the cluster), the API server the coordinator itself talks to, and the
// endpoints of the coordinator's configuration.
func targetIsolation(apiServer string, probes []coordinator.Endpoint) coordinator.TargetIsolation {
	t := coordinator.TargetIsolation{Endpoints: probes}
	if conf, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		t.ClusterDNS = isolation.Nameservers(conf)
	}
	if u, err := url.Parse(apiServer); err == nil && u.Host != "" {
		host := u.Host
		if u.Port() == "" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
		t.APIServers = []string{host}
	}
	return t
}

// coordinate runs a pass every interval, and at once on a wake, until ctx ends, and records the end of every complete
// one in passed; each pass first makes the move the schedule rests on (first) and afterwards the extra moves.
func coordinate(ctx context.Context, scheduler *coordinator.Scheduler, runner *coordinator.Runner, first extraPass, extras []extraPass, every time.Duration, passed *metrics.Family, log *slog.Logger, wake <-chan struct{}) {
	coordinateEvery(ctx, func() {
		// a failed evaluation never holds the runs back: its last refusals stand until their measurement is too old
		if err := first.pass(ctx); err != nil {
			log.Error(first.name+" pass failed", "error", err)
		}
		if coordinatorPass(ctx, scheduler, runner, log) {
			passed.Set(nil, float64(runner.Now().Unix()))
		}
		// a move beside the runs' never holds them back, nor makes their pass incomplete
		for _, extra := range extras {
			if err := extra.pass(ctx); err != nil {
				log.Error(extra.name+" pass failed", "error", err)
			}
		}
	}, every, wake)
}

// holdEvery is how often the leader looks for restores that hold after a step that restricted their copy: well within
// a hold (coordinator.restrictHold, 30 seconds), whatever a pass takes.
const holdEvery = 2 * time.Second

// lead runs the leader's passes (coordinate) and, beside them until ctx ends, reads the restores' holds every interval:
// a pass can take longer than a hold lasts, so a hold read only by the pass would be missed.
func lead(ctx context.Context, holds func(context.Context) error, every time.Duration, log *slog.Logger, passes func(context.Context)) {
	go func() {
		for {
			if err := holds(ctx); err != nil && ctx.Err() == nil {
				log.Error("holds pass failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	}()
	passes(ctx)
}

// extraPass is a move of the leader's beside the runs': the replacement checks, the enrollment coverage, the recovery
// bundle.
type extraPass struct {
	name string
	pass func(context.Context) error
}

// passGap is the shortest time between two passes that wakes start: a burst of changes runs one pass, not one each.
const passGap = time.Second

// coordinateEvery runs pass at once, then every interval and after each wake, at most once per passGap, until ctx
// ends. A wake that comes during a pass runs the next one right after it.
func coordinateEvery(ctx context.Context, pass func(), every time.Duration, wake <-chan struct{}) {
	for {
		pass()
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		case <-wake:
			select {
			case <-ctx.Done():
				return
			case <-time.After(passGap):
			}
		}
	}
}

// watchRuns wakes the coordinator whenever a run's Job or Pod (labelled with the run's UID), a policy's list or access Job,
// a Backup or a Restore changes, so a finished step moves on at once instead of at the next interval, and a listing that
// ended is recorded before a copy's exposure is judged without it. The interval's passes stay: a change
// the watch misses waits for one. It returns once the watch's caches are filled.
func watchRuns(ctx context.Context, kube kubernetes.Interface, platform dynamic.Interface, wake chan<- struct{}) error {
	nudge := func(any) {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	handler := cache.ResourceEventHandlerFuncs{AddFunc: nudge, UpdateFunc: func(_, o any) { nudge(o) }, DeleteFunc: nudge}
	runs := informers.NewSharedInformerFactoryWithOptions(kube, 0, informers.WithTweakListOptions(func(o *metav1.ListOptions) {
		o.LabelSelector = api.Key("run")
	}))
	listings := informers.NewSharedInformerFactoryWithOptions(kube, 0, informers.WithTweakListOptions(func(o *metav1.ListOptions) {
		o.LabelSelector = coordinator.LabelExternalPolicy
	}))
	readings := informers.NewSharedInformerFactoryWithOptions(kube, 0, informers.WithTweakListOptions(func(o *metav1.ListOptions) {
		o.LabelSelector = coordinator.LabelExternalAccess
	}))
	records := dynamicinformer.NewDynamicSharedInformerFactory(platform, 0)
	for _, informer := range []cache.SharedIndexInformer{
		runs.Batch().V1().Jobs().Informer(), runs.Core().V1().Pods().Informer(), listings.Batch().V1().Jobs().Informer(), readings.Batch().V1().Jobs().Informer(),
		records.ForResource(coordinator.Backups).Informer(), records.ForResource(coordinator.Restores).Informer(),
	} {
		if _, err := informer.AddEventHandler(handler); err != nil {
			return err
		}
	}
	runs.Start(ctx.Done())
	listings.Start(ctx.Done())
	readings.Start(ctx.Done())
	records.Start(ctx.Done())
	for _, factory := range []informers.SharedInformerFactory{runs, listings, readings} {
		for typ, synced := range factory.WaitForCacheSync(ctx.Done()) {
			if !synced {
				return fmt.Errorf("the watch of %v did not start", typ)
			}
		}
	}
	for gvr, synced := range records.WaitForCacheSync(ctx.Done()) {
		if !synced {
			return fmt.Errorf("the watch of %v did not start", gvr)
		}
	}
	return nil
}

// coordinatorPass schedules the due runs, collects the journal and advances every procedure Restore and every Backup
// once. It reports whether the pass reached all of them: a run whose move fails is retried in the next pass and does
// not make the pass incomplete, a failed listing does.
func coordinatorPass(ctx context.Context, scheduler *coordinator.Scheduler, runner *coordinator.Runner, log *slog.Logger) bool {
	complete := true
	if err := scheduler.Pass(ctx); err != nil {
		log.Error("schedule pass failed", "error", err)
		complete = false
	}
	if err := runner.CollectJournal(ctx); err != nil {
		log.Error("journal collection failed", "error", err)
		complete = false
	}
	if err := runner.ReconcileImports(ctx); err != nil {
		log.Error("import status failed", "error", err)
		complete = false
	}
	runs, err := runner.Platform.Resource(coordinator.Backups).List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Error("list runs failed", "error", err)
		complete = false
	}
	restores, err := runner.Platform.Resource(coordinator.Restores).List(ctx, metav1.ListOptions{})
	if err != nil {
		log.Error("list restores failed", "error", err)
		complete = false
	}
	if restores != nil {
		for i := range restores.Items {
			r := &restores.Items[i]
			if _, bound, _ := unstructured.NestedFieldNoCopy(r.Object, "spec", "dataSetRef"); !bound {
				continue // a legacy Restore: the controller's
			}
			for range 8 {
				version := r.GetResourceVersion()
				if err := runner.ReconcileRestore(ctx, r); err != nil {
					moveFailed(log, "restore", err, "namespace", r.GetNamespace(), "restore", r.GetName())
					break
				}
				if r.GetResourceVersion() == version {
					break
				}
			}
		}
		// the Restores that ended before this coordinator kept a record of every restore get theirs, once
		if err := runner.RecordFinished(ctx, restores.Items); err != nil {
			log.Error("records of the finished restores failed", "error", err)
		}
	}
	if runs != nil {
		for i := range runs.Items {
			b := &runs.Items[i]
			// Several moves per pass while each one makes progress; the next pass continues the rest.
			for range 8 {
				version := b.GetResourceVersion()
				if err := runner.Reconcile(ctx, b); err != nil {
					moveFailed(log, "run", err, "namespace", b.GetNamespace(), "backup", b.GetName())
					break
				}
				if b.GetResourceVersion() == version {
					break
				}
			}
		}
	}
	return complete
}

// moveFailed logs a failed move of a run (what: "restore" or "run"). A conflict is an optimistic-lock race: the run
// changed by another write, such as its admission or a person's edit, since the pass read it, and the next pass reads
// it again and carries on, so it is logged at debug. Every other failure is an error.
func moveFailed(log *slog.Logger, what string, err error, attrs ...any) {
	if apierrors.IsConflict(err) {
		log.Debug(what+" move retried at the next pass: the "+what+" changed since it was read", append(attrs, "error", err)...)
		return
	}
	log.Error(what+" move failed", append(attrs, "error", err)...)
}

// serviceAccountTokenFile is the token the coordinator signs in to the API server with.
const serviceAccountTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"

// tokenAudiences are the audiences of the coordinator's own token, which the API server accepts: no grant gives a step
// a token for them. The token's signature is the API server's to check; only its claim aud is read.
func tokenAudiences(file string) ([]string, error) {
	claims, err := tokenClaims(file)
	if err != nil {
		return nil, err
	}
	var one string
	if json.Unmarshal(claims.Aud, &one) == nil && one != "" {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(claims.Aud, &many); err != nil || len(many) == 0 {
		return nil, errors.New("the token names no audience")
	}
	return many, nil
}

// tokenSubject is the username the API server knows the token's ServiceAccount by, its subject claim
// (system:serviceaccount:<namespace>:<name>).
func tokenSubject(file string) (string, error) {
	claims, err := tokenClaims(file)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(claims.Sub, "system:serviceaccount:") {
		return "", errors.New("the token names no ServiceAccount")
	}
	return claims.Sub, nil
}

type jwtClaims struct {
	Aud json.RawMessage `json:"aud"`
	Sub string          `json:"sub"`
}

// tokenClaims reads the claims of the JWT in file, unverified: the coordinator's own token, which the kubelet wrote.
func tokenClaims(file string) (jwtClaims, error) {
	var claims jwtClaims
	raw, err := os.ReadFile(file)
	if err != nil {
		return claims, err
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ".")
	if len(parts) != 3 {
		return claims, errors.New("the token is no JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return claims, err
	}
	return claims, json.Unmarshal(payload, &claims)
}

// TransferResources are the seal, stream and fetch workers' sizes with the memory limit memory (--transfer-memory),
// the CPU limit cpu (--transfer-cpu) and the CPU request cpuRequest (--transfer-cpu-request):
// coordinator.TransferResources' memory limit and CPU request for an empty memory or cpuRequest, and no CPU limit for an
// empty cpu. A request that is no positive quantity, and a limit below the workers' request, are refused.
func TransferResources(memory, cpu, cpuRequest string) (core.ResourceRequirements, error) {
	out := *coordinator.TransferResources.DeepCopy()
	if cpuRequest != "" {
		request, err := resource.ParseQuantity(cpuRequest)
		if err != nil {
			return core.ResourceRequirements{}, fmt.Errorf("--transfer-cpu-request: %w", err)
		}
		if request.Sign() <= 0 {
			return core.ResourceRequirements{}, fmt.Errorf("--transfer-cpu-request %s is no positive quantity", cpuRequest)
		}
		out.Requests[core.ResourceCPU] = request
	}
	for _, l := range []struct {
		flag, value string
		name        core.ResourceName
	}{{"--transfer-memory", memory, core.ResourceMemory}, {"--transfer-cpu", cpu, core.ResourceCPU}} {
		if l.value == "" {
			continue
		}
		limit, err := resource.ParseQuantity(l.value)
		if err != nil {
			return core.ResourceRequirements{}, fmt.Errorf("%s: %w", l.flag, err)
		}
		if request := out.Requests[l.name]; limit.Cmp(request) < 0 {
			return core.ResourceRequirements{}, fmt.Errorf("%s %s is below the workers' %s request %s", l.flag, l.value, l.name, request.String())
		}
		out.Limits[l.name] = limit
	}
	return out, nil
}
