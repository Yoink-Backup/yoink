package s3

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// HeaderVersionID is the header in which object storage names the version a write made or a read returned.
const HeaderVersionID = "x-amz-version-id"

type versionsResult struct {
	XMLName             xml.Name `xml:"ListVersionsResult"`
	Bucket              string   `xml:"Name"`
	IsTruncated         *bool    `xml:"IsTruncated"`
	NextKeyMarker       string   `xml:"NextKeyMarker"`
	NextVersionIDMarker string   `xml:"NextVersionIdMarker"`
	Versions            []struct {
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Version"`
	DeleteMarkers []struct {
		Key          string `xml:"Key"`
		VersionID    string `xml:"VersionId"`
		IsLatest     bool   `xml:"IsLatest"`
		LastModified string `xml:"LastModified"`
	} `xml:"DeleteMarker"`
}

// ListVersions returns every version and delete marker under prefix (ListObjectVersions, all pages).
func (c *Client) ListVersions(ctx context.Context, bucket, prefix string) ([]store.Version, error) {
	return c.listVersions(ctx, bucket, prefix, false)
}

// VersionAbsent cross-checks a failed exact-version read against a complete, bucket-identified listing.
func (c *Client) VersionAbsent(ctx context.Context, bucket, key, version string) (bool, error) {
	if key == "" || version == "" || version == "null" {
		return false, fmt.Errorf("an exact object key and version are required")
	}
	versions, err := c.listVersions(ctx, bucket, key, true)
	if err != nil {
		return false, err
	}
	for _, v := range versions {
		if v.Key == "" || v.VersionID == "" {
			return false, fmt.Errorf("incomplete identity in version listing")
		}
		if v.Key == key && v.VersionID == version {
			return false, nil
		}
	}
	return true, nil
}

func (c *Client) listVersions(ctx context.Context, bucket, prefix string, verifyBucket bool) ([]store.Version, error) {
	var out []store.Version
	keyMarker, versionMarker := "", ""
	seen := map[[2]string]bool{}
	for {
		q := url.Values{"versions": {""}, "prefix": {prefix}}
		if keyMarker != "" {
			q.Set("key-marker", keyMarker)
			q.Set("version-id-marker", versionMarker)
		}
		resp, err := c.do(ctx, http.MethodGet, c.base(bucket)+"/?"+q.Encode(), nil, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode/100 != 2 {
			err := errorOf("ListObjectVersions", bucket, "list versions "+bucket, resp)
			resp.Body.Close()
			return nil, err
		}
		body, err := store.ReadLimited(resp.Body, 64<<20)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		var page versionsResult
		if err := xml.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("list versions %s: no ListVersionsResult: %w", bucket, err)
		}
		for _, v := range page.Versions {
			modified, _ := time.Parse(time.RFC3339, v.LastModified)
			out = append(out, store.Version{Key: v.Key, VersionID: v.VersionID, Latest: v.IsLatest, Size: v.Size, LastModified: modified.UTC()})
		}
		for _, m := range page.DeleteMarkers {
			modified, _ := time.Parse(time.RFC3339, m.LastModified)
			out = append(out, store.Version{Key: m.Key, VersionID: m.VersionID, Latest: m.IsLatest, DeleteMarker: true, LastModified: modified.UTC()})
		}
		if verifyBucket && (page.Bucket != bucket || page.IsTruncated == nil) {
			return nil, fmt.Errorf("version inventory lacks a matching bucket or explicit pagination state")
		}
		if page.IsTruncated == nil || !*page.IsTruncated {
			return out, nil
		}
		if page.NextKeyMarker == "" {
			return nil, fmt.Errorf("list versions %s: truncated without a key marker", bucket)
		}
		keyMarker, versionMarker = page.NextKeyMarker, page.NextVersionIDMarker
		next := [2]string{keyMarker, versionMarker}
		if seen[next] {
			return nil, fmt.Errorf("list versions %s: repeated pagination markers", bucket)
		}
		seen[next] = true
	}
}

// VersionURL is the unsigned URL of one version of an object.
func (c *Client) VersionURL(bucket, key, versionID string) string {
	return c.ObjectURL(bucket, key) + "?versionId=" + Encode(versionID, false)
}

// GetVersion reads one version of an object whole, at most limit bytes.
func (c *Client) GetVersion(ctx context.Context, bucket, key, versionID string, limit int64) ([]byte, error) {
	resp, err := c.do(ctx, http.MethodGet, c.VersionURL(bucket, key, versionID), nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, errorOf("GetObject", bucket, "get "+key, resp)
	}
	return store.ReadLimited(resp.Body, limit)
}

// GetRange reads length bytes of a version of an object (the current one for versionID "") from offset, fewer at its
// end: one short request per range, so a large object is read without a request that outlives the client's timeout.
func (c *Client) GetRange(ctx context.Context, bucket, key, versionID string, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 1 {
		return nil, fmt.Errorf("get %s: an invalid range", key)
	}
	u := c.ObjectURL(bucket, key)
	if versionID != "" {
		u = c.VersionURL(bucket, key, versionID)
	}
	resp, err := c.do(ctx, http.MethodGet, u, nil, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return nil, errorOf("GetObject", bucket, "get "+key, resp)
	}
	return store.ReadLimited(resp.Body, length)
}

// OpenVersion streams one version of an object; the caller closes it.
func (c *Client) OpenVersion(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, error) {
	body, _, err := c.OpenVersionHeaders(ctx, bucket, key, versionID)
	return body, err
}

// OpenVersionHeaders streams one version of an object with its response headers, among them its metadata (Metadata);
// versionID "" means the current one. The caller closes it.
func (c *Client) OpenVersionHeaders(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, http.Header, error) {
	u := c.ObjectURL(bucket, key)
	if versionID != "" {
		u = c.VersionURL(bucket, key, versionID)
	}
	resp, err := c.do(ctx, http.MethodGet, u, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, nil, errorOf("GetObject", bucket, "get "+key, resp)
	}
	return resp.Body, resp.Header, nil
}

// HeadVersion reads the metadata of one version of an object, among them its lock; versionID "" means the current one.
func (c *Client) HeadVersion(ctx context.Context, bucket, key, versionID string) (http.Header, error) {
	u := c.ObjectURL(bucket, key)
	if versionID != "" {
		u = c.VersionURL(bucket, key, versionID)
	}
	resp, err := c.do(ctx, http.MethodHead, u, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &store.Error{Op: "head " + key, Action: "HeadObject", Bucket: bucket, Status: resp.StatusCode}
	}
	return resp.Header, nil
}

// LegalHoldVersion reads the explicit legal-hold state of one exact S3 version when HEAD omits it.
func (c *Client) LegalHoldVersion(ctx context.Context, bucket, key, version string) (string, error) {
	if version == "" || version == "null" {
		return "", fmt.Errorf("an exact version is required for legal hold")
	}
	u := c.ObjectURL(bucket, key) + "?legal-hold=&versionId=" + Encode(version, false)
	resp, err := c.do(ctx, http.MethodGet, u, nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errorOf("GetObjectLegalHold", bucket, "get version legal hold", resp)
	}
	body, err := store.ReadLimited(resp.Body, 16<<10)
	if err != nil {
		return "", err
	}
	var hold struct {
		XMLName xml.Name `xml:"LegalHold"`
		Status  string   `xml:"Status"`
	}
	if xml.Unmarshal(body, &hold) != nil || (hold.Status != "OFF" && hold.Status != "ON") {
		return "", fmt.Errorf("unknown version legal hold")
	}
	return hold.Status, nil
}

// PresignVersion is Presign of one version of an object (a read of it, which a restore makes by version).
func (c *Client) PresignVersion(method, bucket, key, versionID string, headers map[string]string, expires time.Duration) (store.Grant, error) {
	return c.presign(method, bucket, key, map[string]string{"versionId": versionID}, headers, expires)
}
