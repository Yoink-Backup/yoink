// Package assetapproval authenticates the authorization for a single retained
// recovery asset against the operator's independent Ed25519 trust roots.
package assetapproval

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/Yoink-Backup/yoink/internal/dsse"
)

const purpose = "application/vnd.yoink.recovery-asset.v1+json"

type statement struct {
	Role     string `json:"role"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
	Size     *int64 `json:"size"`
}

// Verify checks the expected role, platform and exact file bytes against the signed
// statement. Its result describes only the bytes read during this invocation.
func Verify(ctx context.Context, asset, approval, role, platform string, keys []string) (string, error) {
	switch role {
	case "launcher", "kernel", "guest-rootfs", "guest-executor", "oci-manifest", "launcher-library":
	default:
		return "", errors.New("unknown asset role")
	}
	raw, err := dsse.Read(approval, purpose, keys)
	if err != nil {
		return "", err
	}
	var s statement
	if err = json.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	if s.Role != role || s.Platform != platform || platform == "" {
		return "", errors.New("approved role or platform differs from the requested asset")
	}
	if s.Size == nil || *s.Size < 0 {
		return "", errors.New("asset approval needs a nonnegative size")
	}
	f, err := os.Open(asset)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != *s.Size {
		return "", errors.New("asset type or size differs from approval")
	}
	hash := sha256.New()
	buf := make([]byte, 128<<10)
	var count int64
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := f.Read(buf)
		count += int64(n)
		if count > *s.Size {
			return "", errors.New("asset grew during verification")
		}
		hash.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	digest := fmt.Sprintf("sha256:%x", hash.Sum(nil))
	if count != *s.Size || digest != s.Digest {
		return "", errors.New("asset digest or size differs from approval")
	}
	return digest, nil
}
