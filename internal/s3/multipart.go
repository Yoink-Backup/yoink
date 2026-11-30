package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// A multipart upload writes one object of several parts (CreateMultipartUpload, UploadPart, CompleteMultipartUpload),
// for an object larger than one request should carry: a restore of a bucket data set puts an object back part by part,
// in the platform's part size, which object storage's minimum part size (5 MiB) never exceeds. None of these errors names
// the key: callers name it if they may.

// CreateUpload begins a multipart upload of key and returns its upload ID; headers are sent and signed (the object's
// metadata, which the completed object keeps).
func (c *Client) CreateUpload(ctx context.Context, bucket, key string, headers map[string]string) (string, error) {
	resp, err := c.do(ctx, http.MethodPost, c.ObjectURL(bucket, key)+"?uploads=", nil, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("CreateMultipartUpload", bucket, "create upload", resp)
	}
	var result struct {
		UploadID string `xml:"UploadId"`
	}
	data, err := store.ReadLimited(resp.Body, 64<<10)
	if err == nil {
		err = xml.Unmarshal(data, &result)
	}
	if err == nil && result.UploadID == "" {
		err = errors.New("object storage named no upload ID")
	}
	return result.UploadID, err
}

// UploadPart uploads part n (from 1) of an upload with its checksum and returns its ETag.
func (c *Client) UploadPart(ctx context.Context, bucket, key, uploadID string, n int, body []byte) (string, error) {
	u := fmt.Sprintf("%s?partNumber=%d&uploadId=%s", c.ObjectURL(bucket, key), n, Encode(uploadID, false))
	resp, err := c.do(ctx, http.MethodPut, u, body, map[string]string{HeaderChecksum: store.Checksum(body)})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return "", errorOf("UploadPart", bucket, fmt.Sprintf("upload part %d", n), resp)
	}
	tag := resp.Header.Get("ETag")
	if tag == "" {
		return "", fmt.Errorf("upload part %d: object storage named no ETag", n)
	}
	return tag, nil
}

// CompleteUpload makes the object of an upload's parts, in order, and returns its version ID; headers are sent and
// signed (If-None-Match: * never replaces a current version).
func (c *Client) CompleteUpload(ctx context.Context, bucket, key, uploadID string, tags []string, headers map[string]string) (string, error) {
	type part struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	request := struct {
		XMLName xml.Name `xml:"CompleteMultipartUpload"`
		Parts   []part   `xml:"Part"`
	}{}
	for i, tag := range tags {
		request.Parts = append(request.Parts, part{PartNumber: i + 1, ETag: tag})
	}
	body, err := xml.Marshal(request)
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, http.MethodPost, c.ObjectURL(bucket, key)+"?uploadId="+Encode(uploadID, false), body, headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", errorOf("CompleteMultipartUpload", bucket, "complete upload", resp)
	}
	data, err := store.ReadLimited(resp.Body, 64<<10)
	if err != nil {
		return "", fmt.Errorf("read complete upload response: %w", err)
	}
	// store.Object storage can return HTTP 200 before reporting a failure in the body.
	var result struct {
		XMLName xml.Name
		Code    string `xml:"Code"`
	}
	if err := xml.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("decode complete upload response: %w", err)
	}
	switch result.XMLName.Local {
	case "Error":
		return "", &store.Error{Op: "complete upload", Action: "CompleteMultipartUpload", Bucket: bucket, Status: http.StatusInternalServerError, Code: result.Code}
	case "CompleteMultipartUploadResult":
	default:
		return "", fmt.Errorf("unexpected complete upload response %q", result.XMLName.Local)
	}
	return resp.Header.Get(HeaderVersionID), nil
}

// AbortUpload discards an upload and the parts it holds.
func (c *Client) AbortUpload(ctx context.Context, bucket, key, uploadID string) error {
	resp, err := c.do(ctx, http.MethodDelete, c.ObjectURL(bucket, key)+"?uploadId="+Encode(uploadID, false), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return errorOf("AbortMultipartUpload", bucket, "abort upload", resp)
	}
	return nil
}
