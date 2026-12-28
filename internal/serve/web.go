package serve

import (
	"context"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/validate"
	"github.com/Yoink-Backup/yoink/internal/web"
)

func runWeb(ctx context.Context, args []string) error {
	fs := flagset.New("web", flag.ContinueOnError)
	fleet := fs.String("fleet", "", "platform-owned JSON inventory of Kubernetes APIs and CA bundles")
	cluster := fs.String("cluster", "", "this cluster's name in backup records")
	ca := fs.String("kube-ca", "/etc/yoink/kubernetes/ca.crt", "the mounted public CA bundle of this cluster's API")
	enableJobs := fs.Bool("enable-jobs", false, "allow caller-authenticated backup and restore requests under enforced admission")
	jobOrigin := fs.String("job-origin", "", "the exact HTTPS origin allowed to submit browser job forms")
	holders := fs.String("right-holders", "/etc/yoink-rights/holders.json", "the platform's JSON map from a right the actions need to the group that holds it (optional)")
	confirmationKey := fs.String("confirmation-key", "", "a file of at least 32 random bytes which every replica signs the confirmations of the actions that plan first with (default: a random key of this process)")
	listen := fs.String("listen", ":8080", "the web and status API listen address")
	stopDelay := fs.Duration("stop-delay", StopDelay, "how long the server keeps taking requests, its readiness failing, after it is told to stop and before it drains")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("web takes no positional arguments")
	}
	if *fleet != "" && *cluster != "" {
		return errors.New("a fleet inventory supplies the per-cluster settings")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	var handler http.Handler
	jobs := web.Jobs{Enabled: *enableJobs, Origin: *jobOrigin}
	var err error
	if jobs.Holders, err = web.ReadRightHolders(*holders); err != nil {
		return err
	}
	if *confirmationKey != "" {
		if jobs.ConfirmationKey, err = os.ReadFile(*confirmationKey); err != nil {
			return err
		}
	}
	if *fleet != "" {
		handler, err = web.LoadFleet(*fleet, jobs)
	} else {
		address := net.JoinHostPort(os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT"))
		handler, err = web.NewHandler(*cluster, address, *ca, jobs)
	}
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	// a shutdown ends the pages' live streams at once and drains every other request
	streamsEnd := make(chan struct{})
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Minute, IdleTimeout: time.Minute,
		BaseContext: func(net.Listener) context.Context { return web.StreamsEnd(context.Background(), streamsEnd) },
	}
	server.RegisterOnShutdown(func() { close(streamsEnd) })
	return Serve(ctx, server, ln, *stopDelay, 10*time.Second)
}
