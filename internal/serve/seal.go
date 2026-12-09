package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Yoink-Backup/yoink/internal/api"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
	"github.com/Yoink-Backup/yoink/internal/worker"
)

// sealPoint runs a coordinator's seal Job: it writes the captured point and reports the sealed run as the container's
// termination message, which the coordinator records on the Backup.
func sealPoint(ctx context.Context, job *worker.Job, backup, point, dir, records string) error {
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
	sealed, sealErr := job.Seal(ctx, worker.SealInput{Backup: backup, Point: point, Catalog: catalog, Evidence: evidence, Chain: chain, Outputs: outputs, Compression: compression, Records: records})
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
