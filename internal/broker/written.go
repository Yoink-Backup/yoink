package broker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"

	"github.com/Yoink-Backup/yoink/internal/store"
)

// Written asks whether an object of a seal's current run exists with the size and checksum its upload had: a create-only
// upload that answered 412 after an attempt whose answer was lost.
type Written struct {
	DataSet string `json:"dataSet"`
	Run     string `json:"run"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"` // base64
}

// WrittenAnswer says whether the object is the one the seal wrote, and its version.
type WrittenAnswer struct {
	Written   bool   `json:"written"`
	VersionID string `json:"versionId,omitempty"`
}

// written answers a seal of its current run whether the object it names holds exactly the bytes it uploaded: the same
// size and SHA-256, from what the backend stored or, where it keeps no checksum, read back whole.
func (s *Server) written(ctx context.Context, namespace string, in Written) (WrittenAnswer, error) {
	d, err := s.dataSet(ctx, namespace, in.DataSet)
	if err != nil {
		return WrittenAnswer{}, err
	}
	if err := s.fresh(in.Run); err != nil {
		return WrittenAnswer{}, err
	}
	bucket, key, err := s.uploadTarget(d, in.Run, in.Name)
	if err != nil {
		return WrittenAnswer{}, err
	}
	c, err := s.writer(bucket)
	if err != nil {
		return WrittenAnswer{}, err
	}
	info, err := c.Head(ctx, key, "")
	switch {
	case store.StatusOf(err) == http.StatusNotFound:
		return WrittenAnswer{}, nil
	case err != nil:
		return WrittenAnswer{}, store.Keyless(err)
	case info.Size != in.Size:
		return WrittenAnswer{}, nil
	}
	body, _, sum, err := c.OpenChecked(ctx, key)
	if err != nil {
		return WrittenAnswer{}, store.Keyless(err)
	}
	defer body.Close()
	if sum == "" {
		h := sha256.New()
		if _, err := io.Copy(h, io.LimitReader(body, in.Size+1)); err != nil {
			return WrittenAnswer{}, store.Keyless(err)
		}
		sum = base64.StdEncoding.EncodeToString(h.Sum(nil))
	}
	s.Log.Info("written", "dataSet", d.String(), "run", in.Run, "object", in.Name, "matches", sum == in.SHA256)
	if sum != in.SHA256 {
		return WrittenAnswer{}, nil
	}
	return WrittenAnswer{Written: true, VersionID: info.VersionID}, nil
}
