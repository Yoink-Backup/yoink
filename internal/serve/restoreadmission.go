package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"net/http"
	"os"
	"time"

	"k8s.io/client-go/dynamic"
	authorizationclient "k8s.io/client-go/kubernetes/typed/authorization/v1"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/restoreadmission"
	"github.com/Yoink-Backup/yoink/internal/validate"
)

func runRestoreAdmission(ctx context.Context, args []string) error {
	fs := flagset.New("restore-admission", flag.ContinueOnError)
	requireBinding := fs.Bool("bind-requests", false, "record and validate the original source identities on new Restore requests")
	cluster := fs.String("cluster", "", "installation cluster identity")
	address := fs.String("listen", ":8443", "HTTPS listen address")
	stopDelay := fs.Duration("stop-delay", StopDelay, "how long the server keeps taking requests, its readiness failing, after it is told to stop and before it drains")
	cert := fs.String("cert", "", "mounted webhook TLS certificate")
	key := fs.String("key", "", "mounted webhook TLS private key")
	scheduler := fs.String("scheduler", "", "the coordinator's user name, which may request the tiers' restore tests")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 || *cluster == "" || *cert == "" || *key == "" {
		return errors.New("restore-admission requires a cluster, serving certificate and key")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cfg.UserAgent = "yoink-restore-admission"
	cfg.Timeout = 4 * time.Second
	controller, err := enrollmentController(cfg, *cluster)
	if err != nil {
		return err
	}
	auth, err := authorizationclient.NewForConfig(cfg)
	if err != nil {
		return err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return err
	}
	mux := restoreadmission.Handler(controller.RestoreSubject, controller.TargetStore, restoreadmission.KubeImports(dyn), auth.SubjectAccessReviews(), *requireBinding, *scheduler)
	if _, err := tls.LoadX509KeyPair(*cert, *key); err != nil {
		return err
	}
	// Projected serving certificates rotate without restarting the webhook.
	listener, err := tls.Listen("tcp", *address, &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(*cert, *key)
		return &pair, err
	}})
	if err != nil {
		return err
	}
	return Serve(ctx, &http.Server{Handler: mux, ReadTimeout: 8 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 1 << 16}, listener, *stopDelay, 5*time.Second)
}
