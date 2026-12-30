package coordinator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/broker"
	"github.com/Yoink-Backup/yoink/internal/procedure"
	"github.com/Yoink-Backup/yoink/internal/repository"
)

// BrokerCatalogs reads points' catalogs from the broker as the coordinator's ServiceAccount, with its projected token for
// the broker's audience, read again for every request since the kubelet rotates it.
type BrokerCatalogs struct {
	URL       string
	TokenFile string
	HTTP      *http.Client
}

// PointCatalog returns the point's run, catalog and file list, after checking the manifest against the point's ID and
// the catalog and the file list against the manifest.
func (b BrokerCatalogs) PointCatalog(ctx context.Context, namespace, dataSet, point string) (PointDeclarations, error) {
	return b.catalog(ctx, broker.CatalogRequest{Namespace: namespace, DataSet: dataSet, Point: point})
}

// ImportCatalog returns the point of another cluster's data set through a ClusterBackupImport, checked as PointCatalog
// checks a point of the cluster's own.
func (b BrokerCatalogs) ImportCatalog(ctx context.Context, name, namespace, dataSet, point string) (PointDeclarations, error) {
	return b.catalog(ctx, broker.CatalogRequest{Namespace: namespace, DataSet: dataSet, Point: point, Import: name})
}

func (b BrokerCatalogs) catalog(ctx context.Context, in broker.CatalogRequest) (PointDeclarations, error) {
	point := in.Point
	raw, err := b.post(ctx, "/v1/catalog", in, broker.MaxCatalogAnswer)
	if err != nil {
		return PointDeclarations{}, err
	}
	var answer broker.CatalogAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return PointDeclarations{}, err
	}
	if repository.PointID(answer.Manifest) != point {
		return PointDeclarations{}, fmt.Errorf("the broker answered with another point's manifest")
	}
	m, err := repository.ReadManifest(answer.Manifest)
	if err != nil {
		return PointDeclarations{}, err
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(answer.Catalog)) != m.Checks["catalog"] {
		return PointDeclarations{}, fmt.Errorf("the point's catalog differs from its manifest")
	}
	if fmt.Sprintf("sha256:%x", sha256.Sum256(answer.Evidence)) != m.Checks["evidence"] {
		return PointDeclarations{}, fmt.Errorf("the point's file list differs from its manifest")
	}
	var evidence []procedure.Input
	if err := json.Unmarshal(answer.Evidence, &evidence); err != nil {
		return PointDeclarations{}, fmt.Errorf("the point's file list: %w", err)
	}
	return PointDeclarations{Run: answer.Run, Catalog: answer.Catalog, Evidence: evidence, Outputs: repository.OutputsOf(m)}, nil
}

// Chain returns a chained data set's links around a point (broker.ChainAnswer): with no point, where its newest point
// ends.
func (b BrokerCatalogs) Chain(ctx context.Context, namespace, dataSet, point string) (broker.ChainAnswer, error) {
	raw, err := b.post(ctx, "/v1/chain", broker.CatalogRequest{Namespace: namespace, DataSet: dataSet, Point: point}, 64<<10)
	if err != nil {
		return broker.ChainAnswer{}, err
	}
	var answer broker.ChainAnswer
	return answer, json.Unmarshal(raw, &answer)
}

// PickPoint has the broker pick a data set's oldest kept point or one by chance (broker.PickRequest); "" with why when
// no point qualifies.
func (b BrokerCatalogs) PickPoint(ctx context.Context, namespace, dataSet, selection, seed string, before time.Time) (string, string, error) {
	raw, err := b.post(ctx, "/v1/pick", broker.PickRequest{Namespace: namespace, DataSet: dataSet, Select: selection, Seed: seed, Before: before}, 4<<10)
	if err != nil {
		return "", "", err
	}
	var answer broker.PickAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", "", err
	}
	if answer.Failed != "" {
		return "", "", UnreadablePoint(answer.Failed)
	}
	if !strings.HasPrefix(answer.Point, "sha256:") && answer.Why == "" {
		return "", "", fmt.Errorf("the broker answered with no point")
	}
	return answer.Point, answer.Why, nil
}

// OldestPoints has the broker name a data set's oldest kept points, one per set of frozen declarations
// (broker.OldestRequest); why is why it cannot tell.
func (b BrokerCatalogs) OldestPoints(ctx context.Context, namespace, dataSet string) ([]broker.OldestPoint, string, error) {
	raw, err := b.post(ctx, "/v1/oldest", broker.OldestRequest{Namespace: namespace, DataSet: dataSet}, 1<<20)
	if err != nil {
		return nil, "", err
	}
	var answer broker.OldestAnswer
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, "", err
	}
	if answer.Failed != "" {
		return nil, "", UnreadablePoint(answer.Failed)
	}
	return answer.Points, answer.Why, nil
}

// post sends one request to the broker with the coordinator's token and returns its answer of at most limit bytes.
func (b BrokerCatalogs) post(ctx context.Context, path string, in any, limit int) ([]byte, error) {
	token, err := os.ReadFile(b.TokenFile)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(b.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return nil, Retryable{err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, Retryable{err}
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("the broker's answer exceeds %d bytes", limit)
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("the broker answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return nil, Retryable{err}
		}
		return nil, err
	}
	return raw, nil
}

// Retryable marks an error that a later attempt can overcome: the broker was unreachable, restarting or overloaded.
type Retryable struct{ Err error }

func (r Retryable) Error() string { return r.Err.Error() }
func (r Retryable) Unwrap() error { return r.Err }
