package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// RecallStatus describes availability of one immutable version. A ready object still needs content verification.
type RecallStatus struct {
	State        string     `json:"state"`
	StorageClass string     `json:"storageClass"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
}

var restoreHeader = regexp.MustCompile(`^ongoing-request="(true|false)"(?:\s*,\s*expiry-date="([^"]+)")?$`)

func (c *Client) recallStatus(ctx context.Context, bucket, key, version string) (RecallStatus, error) {
	h, err := c.HeadVersion(ctx, bucket, key, version)
	if err != nil {
		return RecallStatus{}, err
	}
	if h.Get(HeaderVersionID) != version || strings.EqualFold(h.Get("x-amz-delete-marker"), "true") {
		return RecallStatus{}, errors.New("archive metadata differs from the selected object version")
	}
	class := h.Get("x-amz-storage-class")
	if class == "" {
		class = "STANDARD"
	}
	status := RecallStatus{StorageClass: class}
	header := h.Get("x-amz-restore")
	if header != "" {
		fields := restoreHeader.FindStringSubmatch(strings.TrimSpace(header))
		if fields == nil {
			return status, errors.New("unrecognized archive recall header")
		}
		if fields[1] == "true" {
			if fields[2] != "" {
				return status, errors.New("pending recall has an unexpected expiry")
			}
			status.State = "pending"
			return status, nil
		}
		if fields[2] != "" {
			expiry, err := http.ParseTime(fields[2])
			if err != nil {
				return status, errors.New("invalid archive recall expiry")
			}
			status.ExpiresAt = &expiry
			if c.now().Before(expiry) {
				status.State = "available"
				return status, nil
			}
			// An expired temporary copy is no longer evidence of readability.
			status.State = "archived"
			return status, nil
		}
	}
	switch class {
	case "GLACIER", "DEEP_ARCHIVE":
		if header != "" {
			return status, errors.New("completed temporary recall has no expiry")
		}
		status.State = "archived"
	case "STANDARD", "STANDARD_IA", "ONEZONE_IA", "GLACIER_IR":
		status.State = "available"
	default:
		return status, fmt.Errorf("unknown recall behavior for storage class %q", class)
	}
	return status, nil
}

// RecallVersion observes one exact version, requesting temporary access only when days is positive and it is archived.
// A pending or readable HEAD response suppresses another POST, including on a restarted request.
func (c *Client) RecallVersion(ctx context.Context, bucket, key, version string, days int) (RecallStatus, error) {
	if version == "" || version == "null" || key == "" || days < 0 {
		return RecallStatus{}, errors.New("recall requires an immutable version, object key and nonnegative number of days")
	}
	status, err := c.recallStatus(ctx, bucket, key, version)
	if err != nil || days == 0 || status.State != "archived" {
		return status, err
	}
	body := fmt.Appendf(nil, `<RestoreRequest xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Days>%d</Days></RestoreRequest>`, days)
	resp, err := c.do(ctx, http.MethodPost, c.VersionURL(bucket, key, version)+"&restore=", body, map[string]string{"Content-Type": "application/xml"})
	if err != nil {
		return status, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		err = errorOf("RestoreObject", bucket, "request temporary recall", resp)
		var provider *store.Error
		if !errors.As(err, &provider) || provider.Status != http.StatusConflict || provider.Code != "RestoreAlreadyInProgress" {
			return status, err
		}
	}
	// Acknowledgement only starts the asynchronous operation. Its next HEAD proves readiness.
	return RecallStatus{StorageClass: status.StorageClass, State: "pending"}, nil
}
