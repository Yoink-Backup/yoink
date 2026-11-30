package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/coordinator"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// sealPoint runs a coordinator's seal Job: it writes the captured point and reports the sealed run as the container's
// termination message, which the coordinator records on the Backup.
func sealPoint(ctx context.Context, job *worker.Job, backup, point, dir string) error {
	if backup == "" {
		return errors.New("worker seal needs --backup")
	}
	catalog, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "evidence.json"))
	if err != nil {
		return err
	}
	var evidence []procedure.Input
	if err := json.Unmarshal(raw, &evidence); err != nil {
		return err
	}
	sets, err := sealObjectSets(dir)
	if err != nil {
		return err
	}
	chain, err := sealChain(dir)
	if err != nil {
		return err
	}
	outputs, err := sealOutputs(dir)
	if err != nil {
		return err
	}
	// the compression the coordinator chose for the run (coordinator.sealCompression)
	var compression repository.Compression
	raw, err = os.ReadFile(filepath.Join(dir, "compression.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &compression); err != nil {
		return fmt.Errorf("compression.json: %w", err)
	}
	sealed, sealErr := job.Seal(ctx, worker.SealInput{Backup: backup, Point: point, Catalog: catalog, Evidence: evidence, ObjectSets: sets, Chain: chain, Outputs: outputs, Compression: compression})
	var report api.StepReport
	if sealErr != nil {
		report = failedReport(sealErr)
	} else if report.Result, err = json.Marshal(sealed); err != nil {
		return err
	}
	if out, err := json.Marshal(report); err == nil {
		_ = os.WriteFile("/dev/termination-log", out, 0o644)
	}
	return sealErr
}

// sealChain reads a chained point's bounds (chain.json, absent for any other point).
func sealChain(dir string) (*repository.Chain, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "chain.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var chain repository.Chain
	if err := json.Unmarshal(raw, &chain); err != nil {
		return nil, fmt.Errorf("chain.json: %w", err)
	}
	return &chain, nil
}

// sealOutputs reads the capture outputs the manifest records (outputs.json, absent when the capture reported none).
func sealOutputs(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "outputs.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var outputs map[string]string
	if err := json.Unmarshal(raw, &outputs); err != nil {
		return nil, fmt.Errorf("outputs.json: %w", err)
	}
	return outputs, nil
}

// sealObjectSets reads the seal's object sets (coordinator.SealObjectSet, objectsets.json, absent without any) and each
// one's read-only credential from its mounted directory: the files endpoint, region, bucket, access-key-id and
// secret-access-key.
func sealObjectSets(dir string) ([]worker.ObjectSet, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "objectsets.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var declared []coordinator.SealObjectSet
	if err := json.Unmarshal(raw, &declared); err != nil {
		return nil, fmt.Errorf("objectsets.json: %w", err)
	}
	sets := make([]worker.ObjectSet, 0, len(declared))
	for _, d := range declared {
		src, err := bucketSource(d.Credentials)
		if err != nil {
			return nil, fmt.Errorf("the credential of object set %s: %w", d.Artifact, err)
		}
		sets = append(sets, worker.ObjectSet{Artifact: d.Artifact, Inventory: d.Inventory, Source: src})
	}
	return sets, nil
}

// bucketSource reads a bucket and its key from a mounted credential directory, the files endpoint, region, bucket,
// access-key-id and secret-access-key; an endpoint without a scheme is HTTPS.
func bucketSource(dir string) (worker.BucketSource, error) {
	var src worker.BucketSource
	var errs []error
	for name, field := range map[string]*string{"endpoint": &src.Endpoint, "region": &src.Region, "bucket": &src.Bucket, "access-key-id": &src.AccessKey, "secret-access-key": &src.SecretKey} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		*field = strings.TrimSpace(string(b))
		if err == nil && *field == "" {
			err = fmt.Errorf("an empty %s", name)
		}
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return worker.BucketSource{}, err
	}
	if !strings.Contains(src.Endpoint, "://") {
		src.Endpoint = "https://" + src.Endpoint
	}
	return src, nil
}
