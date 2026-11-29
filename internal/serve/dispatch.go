package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Yoink-Backup/yoink/internal/dispatch"
	"github.com/Yoink-Backup/yoink/internal/enrollment"
	"github.com/Yoink-Backup/yoink/internal/flagset"
	"github.com/Yoink-Backup/yoink/internal/offline"
	"github.com/Yoink-Backup/yoink/internal/procedure"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func runProcedureDispatch(ctx context.Context, args []string) error {
	fs := flagset.New("procedure-dispatch", flag.ContinueOnError)
	cluster := fs.String("cluster", "", "installation identity set by the platform administrator")
	file := fs.String("approval", "", "read-only coordinator approval containing the admitted suspended Job")
	pin := fs.String("digest", "", "independently pinned SHA-256 of the approval bytes")
	follow := fs.Bool("follow", false, "report this request-bound Job on its Restore until it finishes")
	var history, receipt string
	var keys list
	for option, path := range map[string]*string{"history": &history, "receipt": &receipt} {
		fs.Func(option, "protected DataSet history or its signed receipt for a stored Restore", func(value string) error {
			if value == "" || *path != "" {
				return fmt.Errorf("--%s requires one nonempty path", option)
			}
			*path = value
			return nil
		})
	}
	fs.Var(&keys, "history-key", "installation-trusted history authority public key (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *file == "" || *cluster == "" || !claimDigest.MatchString(*pin) {
		return errors.New("procedure-dispatch requires --cluster, --approval and --digest")
	}
	f, err := os.Open(*file)
	if err != nil {
		return err
	}
	defer f.Close()
	const limit = 2 << 20
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if len(raw) > limit || fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != *pin {
		return errors.New("dispatch approval differs from its pin or exceeds size limit")
	}
	var approval dispatch.Approval
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&approval); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing dispatch approval data")
	}
	if approval.Cluster != *cluster {
		return errors.New("dispatch approval belongs to another cluster")
	}
	step, err := procedure.Inspect(approval.Step, approval.StepDigest)
	if err != nil {
		return err
	}
	if err := approval.Validate(step); err != nil {
		return err
	}
	if *follow && approval.RestoreRequest == nil {
		return errors.New("--follow requires a stored Restore")
	}
	if approval.RestoreRequest != nil {
		if history == "" || receipt == "" || len(keys) == 0 {
			return errors.New("request dispatch needs --history, --receipt and --history-key")
		}
		if _, err := offline.VerifyRequestHistory(*approval.RestoreRequest, history, receipt, keys); err != nil {
			return fmt.Errorf("verify requested point: %w", err)
		}
	} else if history != "" || receipt != "" || len(keys) > 0 {
		return errors.New("request dispatch requires a stored Restore in the pinned approval")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	controller, err := enrollmentController(cfg, *cluster)
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	resolve := controller.RestoreSubject
	if step.Phase == "capture" {
		resolve = func(ctx context.Context, namespace, name string) (enrollment.RestoreSource, error) {
			return controller.CaptureSubject(ctx, namespace, name, approval.CaptureInputs)
		}
	}
	if r := approval.RestoreRequest; r != nil {
		resolve = func(ctx context.Context, namespace, name string) (enrollment.RestoreSource, error) {
			source, err := controller.RestoreSubject(ctx, namespace, name)
			if err != nil {
				return source, err
			}
			return source, dispatch.CheckStoredRequest(ctx, controller.Platform, *r)
		}
	}
	if err := approval.Release(ctx, client, *pin, step, resolve, time.Now); err != nil {
		return err
	}
	if *follow {
		if err := approval.Follow(ctx, client, controller.Platform, *pin, step); err != nil {
			return fmt.Errorf("released Job outcome: %w", err)
		}
	}
	return nil
}
