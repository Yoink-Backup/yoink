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
	token, err := os.ReadFile(b.TokenFile)
	if err != nil {
		return PointDeclarations{}, err
	}
	body, err := json.Marshal(broker.CatalogRequest{Namespace: namespace, DataSet: dataSet, Point: point})
	if err != nil {
		return PointDeclarations{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(b.URL, "/")+"/v1/catalog", bytes.NewReader(body))
	if err != nil {
		return PointDeclarations{}, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return PointDeclarations{}, Retryable{err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, broker.MaxCatalogAnswer+1))
	if err != nil {
		return PointDeclarations{}, Retryable{err}
	}
	if len(raw) > broker.MaxCatalogAnswer {
		return PointDeclarations{}, fmt.Errorf("the broker's answer exceeds %d bytes", broker.MaxCatalogAnswer)
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("the broker answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			return PointDeclarations{}, Retryable{err}
		}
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
	return PointDeclarations{Run: answer.Run, Catalog: answer.Catalog, Evidence: evidence}, nil
}

// Retryable marks an error that a later attempt can overcome: the broker was unreachable, restarting or overloaded.
type Retryable struct{ Err error }

func (r Retryable) Error() string { return r.Err.Error() }
func (r Retryable) Unwrap() error { return r.Err }
