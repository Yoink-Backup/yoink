package serve

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"time"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/validate"
)

func runEnrollment(ctx context.Context, args []string, log *slog.Logger) error {
	fs := flagset.New("enrollment", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "the cluster identity supplied by the administrator")
	every := fs.Duration("every", time.Minute, "how often to reconcile enrollment")
	once := fs.Bool("once", false, "reconcile once and exit")
	if err := flagset.Parse(fs, args, os.Stdout); err != nil {
		return err
	}
	if *cluster == "" || *every <= 0 || fs.NArg() != 0 {
		return errors.New("enrollment requires --cluster and a positive --every")
	}
	if err := validate.Stop(ctx); err != nil {
		return err
	}
	config, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	config.UserAgent = "yoink-enrollment"
	c, err := enrollmentController(config, *cluster)
	if err != nil {
		return err
	}
	for {
		results, err := c.Reconcile(ctx)
		// the stores whose points someone else makes, after the platform's own registrations
		external, externalErr := c.ReconcileExternal(ctx)
		err = errors.Join(err, externalErr)
		for _, r := range append(results, external...) {
			log.Info("enrollment", "namespace", r.Namespace, "name", r.Name, "state", r.State)
		}
		if *once {
			return err
		}
		if err != nil {
			log.Error("enrollment pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(*every):
		}
	}
}

func enrollmentController(cfg *rest.Config, cluster string) (enrollment.Controller, error) {
	var c enrollment.Controller
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return c, err
	}
	meta, err := metadata.NewForConfig(cfg)
	if err != nil {
		return c, err
	}
	platform, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return c, err
	}
	return enrollment.Controller{Cluster: cluster, Discovery: disco, Metadata: meta, Platform: platform}, nil
}
