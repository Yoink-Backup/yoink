package worker_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/broker"
)

// unavailableReviewer cannot reach the API server's TokenReview, as while the control plane times out.
type unavailableReviewer struct{}

func (unavailableReviewer) Review(context.Context, string) (string, string, error) {
	return "", "", broker.ReviewUnavailable{Err: errors.New("token review: context deadline exceeded")}
}

// A token the broker could not check, because the TokenReview itself failed, is no invalid token: the broker answers
// 503, which its callers try again, never 401, which ends a restore for good (a restore test that read its catalog while
// the cluster's API server timed out failed with "the token is not valid for the broker").
func TestATokenTheBrokerCouldNotCheckIsUnavailableNotUnauthorized(t *testing.T) {
	p, sealed, _ := sealedPoint(t)
	p.server.Reviewer = unavailableReviewer{}
	for path, body := range map[string]any{
		"/v1/catalog":  broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point},
		"/v1/chain":    broker.CatalogRequest{Namespace: "web-app", DataSet: "orders"},
		"/v1/read":     map[string]string{"point": sealed.Point},
		"/v1/download": map[string]string{"namespace": "web-app"},
	} {
		if code, answer := call(t, p, "coordinator", path, body); code != http.StatusServiceUnavailable {
			t.Errorf("%s answered %d: %s", path, code, answer)
		}
	}
	// a token the API server did review and refuse stays unauthorized
	p.server.Reviewer = reviewer{}
	if code, _ := call(t, p, "coordinator", "/v1/catalog", broker.CatalogRequest{Namespace: "web-app", DataSet: "orders", Point: sealed.Point}); code != http.StatusUnauthorized {
		t.Fatalf("an unknown token answered %d", code)
	}
}
